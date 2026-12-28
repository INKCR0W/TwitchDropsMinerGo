package inventory

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/rewards"
)

const (
	testRewardCampaignID = "reward:a62275d9-9fa6-43b8-9020-6ea9ebe4114b"
	testRewardDropID     = "reward:8659c1c1-5926-11f1-a66f-0a58a9feac02"
)

func mustRefresh(t *testing.T, refresher *Refresher) Snapshot {
	t.Helper()
	snapshot, err := refresher.Refresh(t.Context(), RefreshOptions{})
	if err != nil {
		t.Fatalf("Refresh 返回错误: %v", err)
	}
	return snapshot
}

func assertCompleteCampaigns(t *testing.T, snapshot Snapshot, want ...string) {
	t.Helper()
	got := campaignIDs(snapshot.Inventory)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("活动不匹配: got=%v want=%v", got, want)
	}
	for _, id := range want {
		campaign := snapshot.Campaigns[id]
		if len(campaign.TimedDrops) != 2 || len(campaign.AllowedChannels) != 1 {
			t.Fatalf("活动 %s 不完整: 掉宝 %d 个，限定频道 %d 个", id, len(campaign.TimedDrops), len(campaign.AllowedChannels))
		}
	}
}

func TestRefreshIgnoresErrorsInUnusedFields(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "campaign-1", "campaign-2")
	twitch.update(func(f *fakeTwitch) {
		f.failures = map[string][]responseFailure{
			"campaigns":  {{message: "service error", path: []any{"currentUser", "dropCampaigns", 1, "owner"}}},
			"campaign-1": {{message: "service error", path: []any{"user", "dropCampaign", "owner"}}},
			"campaign-2": {{message: "service error", path: []any{"user", "dropCampaign", "owner"}}},
		}
	})

	assertCompleteCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2")
}

func TestRefreshSkipsFailedCampaignListEntry(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "campaign-1", "campaign-2")
	twitch.update(func(f *fakeTwitch) {
		f.failures = map[string][]responseFailure{"campaigns": {{message: "server error", path: []any{"currentUser", "dropCampaigns", 1}}}}
	})

	assertCompleteCampaigns(t, mustRefresh(t, refresher), "campaign-1")
}

func TestRefreshFailsWhenRequiredDataIsMissing(t *testing.T) {
	t.Parallel()
	campaigns := []any{"currentUser", "dropCampaigns"}
	for name, test := range map[string]struct {
		key     string
		failure responseFailure
	}{
		"活动列表 service error": {"campaigns", responseFailure{message: "service error", path: campaigns}},
		"活动列表 server error":  {"campaigns", responseFailure{message: "server error", path: campaigns}},
		"活动条目出错使列表为 null":    {"campaigns", responseFailure{message: "service error", path: []any{"currentUser", "dropCampaigns", 0, "id"}, null: campaigns}},
		"用户信息出错":             {"campaigns", responseFailure{message: "server error", path: []any{"currentUser"}}},
		"进行中的活动":             {"inventory", responseFailure{message: "server error", path: []any{"currentUser", "inventory", "dropCampaignsInProgress"}}},
		"已领奖励":               {"inventory", responseFailure{message: "server error", path: []any{"currentUser", "inventory", "gameEventDrops"}}},
		"进行中的一个活动":           {"inventory", responseFailure{message: "server error", path: []any{"currentUser", "inventory", "dropCampaignsInProgress", 0}}},
		"掉宝的进度和领取状态":         {"inventory", responseFailure{message: "server error", path: []any{"currentUser", "inventory", "dropCampaignsInProgress", 0, "timeBasedDrops", 0, "self"}}},
		"一项已领奖励":             {"inventory", responseFailure{message: "server error", path: []any{"currentUser", "inventory", "gameEventDrops", 0}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newFakeTwitch(t, "campaign-1")
			twitch.update(func(f *fakeTwitch) {
				f.inProgress = []any{startedCampaign("campaign-1", 12)}
				f.failures = map[string][]responseFailure{test.key: {test.failure}}
			})

			snapshot, err := refresher.Refresh(t.Context(), RefreshOptions{})
			if err == nil {
				t.Fatalf("必需的数据没查到应刷新失败，实际得到 %d 个活动", len(snapshot.Inventory))
			}
			if !strings.Contains(err.Error(), test.failure.message+" (currentUser") {
				t.Fatalf("错误应带原因和出错路径: %v", err)
			}
		})
	}
}

func TestRefreshKeepsRewardCampaignsWhenUnusedFieldFails(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "campaign-1")
	twitch.update(func(f *fakeTwitch) {
		f.rewards = []any{builderCapeRewardCampaignMap()}
		f.failures = map[string][]responseFailure{"rewards": {{message: "service error", path: []any{"currentUser", "dropCampaigns", 0, "owner"}}}}
	})

	if campaign := mustRefresh(t, refresher).Campaigns[testRewardCampaignID]; campaign == nil {
		t.Fatal("无关字段出错时应使用已经查到的奖励活动")
	}
}

func TestRefreshReusesRewardCampaignsWhenQueryFails(t *testing.T) {
	t.Parallel()
	for name, path := range map[string][]any{
		"整个列表": {"rewardCampaignsAvailableToUser"},
		"其中一项": {"rewardCampaignsAvailableToUser", 0, "game"},
		"用户数据": {"currentUser"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newFakeTwitch(t, "campaign-1")
			setFailed := func(now time.Time) {
				twitch.update(func(f *fakeTwitch) {
					f.now = now
					f.failures = map[string][]responseFailure{"rewards": {{message: "service error", path: path}}}
				})
			}

			startsAt := time.Date(2026, 5, 31, 12, 0, 0, 0, time.UTC)
			setFailed(startsAt)
			twitch.update(func(f *fakeTwitch) { f.rewards = []any{builderCapeRewardCampaignMap()} })
			assertCompleteCampaigns(t, mustRefresh(t, refresher), "campaign-1")

			twitch.update(func(f *fakeTwitch) { f.failures = nil })
			if campaign := mustRefresh(t, refresher).Campaigns[testRewardCampaignID]; campaign == nil {
				t.Fatal("查询成功时应带上奖励活动")
			}

			setFailed(startsAt.Add(time.Hour))
			refresher.UpdateRewardProgress(map[string]rewards.Progress{testRewardCampaignID: {MinutesWatched: 3}})
			snapshot := mustRefresh(t, refresher)
			if snapshot.Campaigns["campaign-1"] == nil {
				t.Fatal("普通活动不应受影响")
			}
			if drop := snapshot.Drops[testRewardDropID]; drop == nil || drop.RealCurrentMinutes != 3 {
				t.Fatalf("应沿用上次的奖励活动并按当前分钟换算: %+v", drop)
			}

			setFailed(time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC))
			if campaign := mustRefresh(t, refresher).Campaigns[testRewardCampaignID]; campaign != nil {
				t.Fatalf("到期的奖励活动不应保留: %+v", campaign)
			}
		})
	}
}

func TestRefreshStopsWhenCancelledDuringRewardQuery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, refresher := newFakeTwitch(t)
	query := refresher.gqlClient.Do
	refresher.gqlClient = &fakeGQLClient{doFunc: func(ctx context.Context, operation gql.Operation) (gql.Response, error) {
		if operation.Variables["fetchRewardCampaigns"] == true {
			cancel()
		}
		return query(ctx, operation)
	}}

	if _, err := refresher.Refresh(ctx, RefreshOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("停止时应返回取消错误，实际为 %v", err)
	}
}
