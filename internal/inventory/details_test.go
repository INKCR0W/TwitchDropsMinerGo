package inventory

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"twitchdropsminergo/internal/gql"
)

func TestRefreshHandlesFailedCampaignDetail(t *testing.T) {
	t.Parallel()
	detail := []any{"user", "dropCampaign"}
	for name, failure := range map[string]responseFailure{
		"service error": {message: "service error", path: detail},
		"server error":  {message: "server error", path: detail},
		"没有错误的 null":    {null: detail},
		"限定频道没查到":       {message: "service error", path: []any{"user", "dropCampaign", "allow", "channels"}},
		"游戏 slug 没查到":   {message: "service error", path: []any{"user", "dropCampaign", "game", "slug"}},
		"掉宝不完整":         {message: "server error", path: []any{"user", "dropCampaign", "timeBasedDrops", 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newFakeTwitch(t, "broken", "normal")
			setFailed := func(failed bool) {
				twitch.update(func(f *fakeTwitch) {
					f.failures = nil
					if failed {
						f.failures = map[string][]responseFailure{"broken": {failure}}
					}
				})
			}

			setFailed(true)
			assertCompleteCampaigns(t, mustRefresh(t, refresher), "normal")

			setFailed(false)
			assertCompleteCampaigns(t, mustRefresh(t, refresher), "broken", "normal")

			setFailed(true)
			for range 2 {
				assertCompleteCampaigns(t, mustRefresh(t, refresher), "broken", "normal")
			}
		})
	}
}

func TestIncompleteCampaignWarningExplainsCause(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		failure responseFailure
		want    string
	}{
		{responseFailure{message: "failed integrity check"}, "failed integrity check"},
		{responseFailure{null: []any{"user", "dropCampaign"}}, "响应中没有活动"},
	} {
		twitch, refresher := newFakeTwitch(t, "broken", "normal")
		var logs bytes.Buffer
		refresher.logger = slog.New(slog.NewTextHandler(&logs, nil))
		twitch.fail("broken", test.failure)

		mustRefresh(t, refresher)
		if !strings.Contains(logs.String(), test.want) {
			t.Errorf("告警应说明原因 %q: %s", test.want, logs.String())
		}
	}
}

// 不带路径的错误表示全部数据不可用，附带的数据不能当成查到了
func TestRefreshFailsWhenNoDetailIsUsable(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "campaign-1", "campaign-2")
	failure := []responseFailure{{message: "failed integrity check", null: []any{"user", "dropCampaign", "owner"}}}
	twitch.update(func(f *fakeTwitch) {
		f.failures = map[string][]responseFailure{"campaign-1": failure, "campaign-2": failure}
	})

	if _, err := refresher.Refresh(t.Context(), RefreshOptions{}); err == nil || !strings.Contains(err.Error(), "2 个活动的详情都没有查到") {
		t.Fatalf("应刷新失败，实际得到 %v", err)
	}
}

func TestRefreshForgetsDetailOfDelistedCampaign(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "broken", "normal")
	assertCompleteCampaigns(t, mustRefresh(t, refresher), "broken", "normal")

	twitch.update(func(f *fakeTwitch) { f.listed = []string{"normal"} })
	assertCompleteCampaigns(t, mustRefresh(t, refresher), "normal")

	twitch.update(func(f *fakeTwitch) {
		f.listed = []string{"broken", "normal"}
		f.failures = map[string][]responseFailure{"broken": {{message: "service error", path: []any{"user", "dropCampaign"}}}}
	})
	assertCompleteCampaigns(t, mustRefresh(t, refresher), "normal")
}

func TestRefreshKeepsStartedCampaignWhenDetailFails(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "started", "normal")
	started := startedCampaign("started", 12)
	delete(started, "game")
	twitch.update(func(f *fakeTwitch) {
		f.inProgress = []any{started}
		f.listHasSlug = true
		f.failures = map[string][]responseFailure{"started": {{message: "service error", path: []any{"user", "dropCampaign"}}}}
	})

	snapshot := mustRefresh(t, refresher)
	assertCompleteCampaigns(t, snapshot, "normal", "started")
	if minutes := snapshot.Drops["started-first"].RealCurrentMinutes; minutes != 12 {
		t.Fatalf("库存里的进度应保留: %d", minutes)
	}
	if game := snapshot.Campaigns["started"].Game; game.ID != 7 {
		t.Fatalf("库存里缺少的字段应由活动列表补上: %+v", game)
	}
}

func TestRefreshFailsWhenNoCampaignDetailIsFound(t *testing.T) {
	t.Parallel()
	for name, failure := range map[string]responseFailure{
		"查询 hash 失效":    {message: "PersistedQueryNotFound", null: []any{}},
		"service error": {message: "service error", path: []any{"user", "dropCampaign"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newFakeTwitch(t, "campaign-1", "campaign-2", "campaign-3")
			refresher.chunkSize = 2
			setFailed := func(failed bool) {
				twitch.update(func(f *fakeTwitch) {
					f.inProgress = []any{startedCampaign("campaign-1", 12)}
					f.failures = nil
					if failed {
						f.failures = map[string][]responseFailure{"campaign-1": {failure}, "campaign-2": {failure}, "campaign-3": {failure}}
					}
				})
			}
			assertFailed := func() {
				t.Helper()
				snapshot, err := refresher.Refresh(t.Context(), RefreshOptions{})
				if err == nil || !strings.Contains(err.Error(), failure.message) {
					t.Fatalf("详情一个都没查到应刷新失败并说明原因: 活动 %d 个，错误 %v", len(snapshot.Inventory), err)
				}
			}

			setFailed(true)
			assertFailed()

			setFailed(false)
			assertCompleteCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2", "campaign-3")

			setFailed(true)
			assertFailed()
		})
	}
}

func TestRefreshToleratesFailureOfWholeDetailBatch(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "campaign-1", "campaign-2", "campaign-3")
	refresher.chunkSize = 2
	twitch.update(func(f *fakeTwitch) {
		f.failures = map[string][]responseFailure{"campaign-3": {{message: "service error", path: []any{"user", "dropCampaign"}}}}
	})

	assertCompleteCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2")
}

func TestRefreshFailsWhenDetailRequestFails(t *testing.T) {
	t.Parallel()
	_, refresher := newFakeTwitch(t, "campaign-1")
	requestErr := errors.New("connection reset")
	refresher.gqlClient = &fakeGQLClient{
		doFunc: refresher.gqlClient.Do,
		doBatchFunc: func(context.Context, []gql.Operation) ([]gql.Response, error) {
			return nil, requestErr
		},
	}

	if _, err := refresher.Refresh(t.Context(), RefreshOptions{}); !errors.Is(err, requestErr) {
		t.Fatalf("活动详情请求失败时应刷新失败，实际为 %v", err)
	}
}

func TestRefreshReportsCancellationDuringDetailQuery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	_, refresher := newFakeTwitch(t, "campaign-1")
	refresher.gqlClient = &fakeGQLClient{
		doFunc: refresher.gqlClient.Do,
		doBatchFunc: func(ctx context.Context, _ []gql.Operation) ([]gql.Response, error) {
			cancel(errors.New("interrupt signal received"))
			return nil, ctx.Err()
		},
	}

	if _, err := refresher.Refresh(ctx, RefreshOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("停止时应返回取消错误，实际为 %v", err)
	}
}
