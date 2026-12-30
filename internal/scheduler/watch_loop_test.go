package scheduler

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

func TestWatchLogsChannelAndGameOnSwitch(t *testing.T) {
	t.Parallel()

	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	game := domain.Game{ID: 1, Name: "Rust"}

	scheduler := newTestScheduler(t, testSchedulerOptions{logger: logger})
	trackChannels(scheduler,
		domain.Channel{
			ID:          7,
			Login:       "rustlive",
			DisplayName: "Rust Live",
			ACLBased:    true,
			Stream: &domain.Stream{
				Game:         &game,
				Viewers:      321,
				DropsEnabled: true,
			},
		},
	)

	scheduler.watch(7)

	output := logs.String()
	if !strings.Contains(output, "scheduler.watching_channel_changed") {
		t.Fatalf("缺少切台日志: %q", output)
	}
	if !strings.Contains(output, "channel_login=rustlive") || !strings.Contains(output, "game=Rust") {
		t.Fatalf("切台日志缺少频道或游戏信息: %q", output)
	}
}

func TestWatchLoopKeepsSendingWhileProgressQueryStalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		game := domain.Game{ID: 1, Name: "Watched"}
		campaign := mustCampaign(t, campaignSpec(now, "campaign-stalled-query", game, now.Add(-time.Hour), now.Add(time.Hour), nil))
		tracker := newFakeTracker()
		tracker.applyChannel(domain.Channel{ID: 99, Login: "channel", Stream: &domain.Stream{BroadcastID: 999, Game: &game, DropsEnabled: true}})
		var sentAt []time.Time
		tracker.sendWatchFunc = func(context.Context, int64) (bool, error) {
			sentAt = append(sentAt, time.Now())
			return true, nil
		}
		queries := 0
		scheduler := newTestScheduler(t, testSchedulerOptions{
			tracker: tracker,
			now:     time.Now,
			gqlClient: &fakeGQLClient{doFunc: func(ctx context.Context, _ gql.Operation) (gql.Response, error) {
				queries++
				<-ctx.Done()
				return gql.Response{}, ctx.Err()
			}},
		})
		scheduler.snapshot = snapshotFromCampaigns(campaign)
		scheduler.wantedGames = []domain.Game{game}
		scheduler.watch(99)

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		scheduler.wg.Add(1)
		go scheduler.watchLoop(ctx)
		scheduler.wg.Wait()

		maxGap := DefaultProgressDelay + DefaultWatchInterval
		sentAt = append(sentAt, time.Now())
		for index := 1; index < len(sentAt); index++ {
			if gap := sentAt[index].Sub(sentAt[index-1]); gap > maxGap {
				t.Fatalf("第 %d 次心跳后中断了 %s，超过 %s", index, gap, maxGap)
			}
		}
		if queries < 2 {
			t.Fatalf("应多次查询进度，实际为 %d 次", queries)
		}
		if campaign.Drop("campaign-stalled-query-drop").ExtraCurrentMinutes == 0 {
			t.Fatal("查询超时后应回退到本地补分钟")
		}
	})
}

// 进度查询在两分钟没有推送后开始，查不到增长时每分钟一次
func TestProgressPollingWaitsForPushAndResumesAfterSilence(t *testing.T) {
	t.Parallel()
	now := testTime()
	game := domain.Game{ID: 1, Name: "Watched"}
	campaign := mustCampaign(t, campaignSpec(now, "campaign-push", game, now.Add(-time.Hour), now.Add(time.Hour), nil))
	polls := 0
	current := currentDropGQLClient("campaign-push-drop", 2)
	scheduler := newTestScheduler(t, testSchedulerOptions{
		gqlClient: &fakeGQLClient{doFunc: func(ctx context.Context, op gql.Operation) (gql.Response, error) {
			polls++
			return current.Do(ctx, op)
		}},
	})
	scheduler.snapshot = snapshotFromCampaigns(campaign)
	scheduler.wantedGames = []domain.Game{game}
	first := domain.Channel{ID: 1, Login: "channel", Stream: &domain.Stream{Game: &game, DropsEnabled: true}}
	second := domain.Channel{ID: 2, Login: "second", Stream: first.Stream}
	trackChannels(scheduler, first, second)
	watchFor := func(channel domain.Channel, elapsed time.Duration, wantPolls int) {
		t.Helper()
		settleRounds(t, scheduler, channel, elapsed)
		if polls != wantPolls {
			t.Fatalf("又看了 %s 后应累计查询 %d 次，实际 %d 次", elapsed, wantPolls, polls)
		}
	}
	push := func(minutes int) {
		scheduler.processDropProgress(dropEventMessage{Data: dropEventData{DropID: "campaign-push-drop", CurrentProgressMin: minutes}})
	}

	scheduler.watch(1)
	watchFor(first, 100*time.Second, 0)
	push(1)
	watchFor(first, 100*time.Second, 0)
	push(2)
	watchFor(first, 100*time.Second, 0)
	watchFor(first, 20*time.Second, 1)
	watchFor(first, 40*time.Second, 1)
	watchFor(first, 20*time.Second, 2)
	push(3)
	watchFor(first, 100*time.Second, 2)

	// 换台、停看后重新观看，都应重新等待推送
	scheduler.watch(2)
	watchFor(second, 100*time.Second, 2)
	scheduler.stopWatching(2)
	scheduler.watch(1)
	watchFor(first, 100*time.Second, 2)
	watchFor(first, 20*time.Second, 3)
}

func TestRewardEstimateKeepsMinuteCadenceWhilePollingFails(t *testing.T) {
	t.Parallel()
	now := testTime()
	game := domain.Game{ID: 1, Name: "Watched"}
	campaign := mustCampaign(t, withReward(campaignSpec(now, "campaign-local", game, now.Add(-time.Hour), now.Add(time.Hour), nil)))
	polls := 0
	scheduler := newTestScheduler(t, testSchedulerOptions{
		gqlClient: &fakeGQLClient{doFunc: func(context.Context, gql.Operation) (gql.Response, error) {
			polls++
			return gql.Response{}, errAssert
		}},
	})
	scheduler.snapshot = snapshotFromCampaigns(campaign)
	scheduler.wantedGames = []domain.Game{game}
	channel := domain.Channel{ID: 1, Login: "channel", Stream: &domain.Stream{Game: &game}}
	trackChannels(scheduler, channel)
	scheduler.watch(1)
	for index, want := range []struct{ minutes, polls int }{
		{0, 0}, {0, 0}, {1, 0}, {1, 0}, {1, 0}, {2, 1}, {2, 1}, {2, 1}, {3, 2},
	} {
		settleRounds(t, scheduler, channel, DefaultWatchInterval)
		if minutes := campaign.Drop("campaign-local-drop").CurrentMinutes(); minutes != want.minutes || polls != want.polls {
			t.Fatalf("第 %d 次心跳后不匹配: 分钟 %d 查询 %d，应为 %+v", index+1, minutes, polls, want)
		}
	}
}
