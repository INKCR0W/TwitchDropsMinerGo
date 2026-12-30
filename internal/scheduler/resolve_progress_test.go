package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

var errAssert = errors.New("assert an error")

func TestInventoryRefreshesWhenChannelHasNothingLeftToEarn(t *testing.T) {
	t.Parallel()

	now := testTime()
	game := domain.Game{ID: 1, Name: "Watched"}
	campaign := mustCampaign(t, campaignSpecWithDrop(
		"campaign-full",
		game,
		now.Add(-time.Hour),
		now.Add(time.Hour),
		nil,
		domain.TimedDropSpec{RequiredMinutes: 30, RealCurrentMinutes: 30},
	))

	var logs logBuffer
	scheduler := newTestScheduler(t, testSchedulerOptions{logger: logs.logger(), gqlClient: currentDropGQLClient("", 0)})
	scheduler.snapshot = snapshotFromCampaigns(campaign)
	scheduler.wantedGames = []domain.Game{game}
	channel := domain.Channel{
		ID:    1,
		Login: "channel",
		Stream: &domain.Stream{
			BroadcastID:  1,
			Game:         &game,
			DropsEnabled: true,
		},
	}

	trackChannels(scheduler, channel)
	scheduler.watch(channel.ID)
	settleRounds(t, scheduler, channel, twitchReportTimeout)
	if requested := requestedStep(scheduler); requested != StateInventoryFetch {
		t.Fatalf("观看时长已满但尚未认领时应刷新 inventory 而不是空转: %s", requested)
	}
	settleRounds(t, scheduler, channel, stallDecidedBy)
	if logs.contains(channelStalledLog) {
		t.Fatalf("频道没有问题，不应判停滞\n%s", logs.String())
	}
}

func TestNoStepRequestedWhileCampaignStillEarnable(t *testing.T) {
	t.Parallel()

	now := testTime()
	game := domain.Game{ID: 1, Name: "Watched"}
	campaign := mustCampaign(t, campaignSpecWithDrop(
		"campaign-partial",
		game,
		now.Add(-time.Hour),
		now.Add(time.Hour),
		nil,
		domain.TimedDropSpec{RequiredMinutes: 30, RealCurrentMinutes: 10},
	))

	scheduler := newTestScheduler(t, testSchedulerOptions{})
	scheduler.snapshot = snapshotFromCampaigns(campaign)
	scheduler.wantedGames = []domain.Game{game}
	channel := domain.Channel{
		ID:    1,
		Login: "channel",
		Stream: &domain.Stream{
			BroadcastID:  1,
			Game:         &game,
			DropsEnabled: true,
		},
	}

	settleRounds(t, scheduler, channel, twitchReportTimeout)
	if requested := requestedStep(scheduler); requested != noStep {
		t.Fatalf("活动仍可推进时不应触发状态切换: %s", requested)
	}
}

func currentDropGQLClient(dropID string, currentMinutes int) *fakeGQLClient {
	return &fakeGQLClient{
		doFunc: func(_ context.Context, operation gql.Operation) (gql.Response, error) {
			if operation.OperationName != "DropCurrentSessionContext" {
				return gql.Response{}, nil
			}
			return gql.Response{
				Data: map[string]any{
					"currentUser": map[string]any{
						"dropCurrentSession": map[string]any{
							"dropID":                dropID,
							"currentMinutesWatched": float64(currentMinutes),
						},
					},
				},
			}, nil
		},
	}
}

func TestQueriedMinutesReplaceEstimate(t *testing.T) {
	t.Parallel()

	now := testTime()
	game := domain.Game{ID: 1, Name: "Watched"}
	campaign := mustCampaign(t, campaignSpec(now, "campaign-gql", game, now.Add(-time.Hour), now.Add(time.Hour), nil))
	drop := campaign.Drop("campaign-gql-drop")
	drop.ExtraCurrentMinutes = 5

	scheduler := newTestScheduler(t, testSchedulerOptions{
		gqlClient: currentDropGQLClient("campaign-gql-drop", 12),
	})
	scheduler.snapshot = snapshotFromCampaigns(campaign)
	scheduler.wantedGames = []domain.Game{game}
	channel := domain.Channel{
		ID:    1,
		Login: "channel",
		Stream: &domain.Stream{
			BroadcastID:  1,
			Game:         &game,
			DropsEnabled: true,
		},
	}

	settleRounds(t, scheduler, channel, twitchReportTimeout)

	if drop.RealCurrentMinutes != 12 {
		t.Fatalf("应采用 Twitch 返回的权威分钟数, got=%d", drop.RealCurrentMinutes)
	}
	if drop.ExtraCurrentMinutes != 0 {
		t.Fatalf("同步权威进度后应清零本地估算, got=%d", drop.ExtraCurrentMinutes)
	}
}

func TestQueriedMinutesAreLogged(t *testing.T) {
	t.Parallel()

	now := testTime()
	game := domain.Game{ID: 1, Name: "Watched"}
	campaign := mustCampaign(t, campaignSpec(now, "campaign-gql", game, now.Add(-time.Hour), now.Add(time.Hour), nil))

	var logs logBuffer
	scheduler := newTestScheduler(t, testSchedulerOptions{
		logger:    logs.logger(),
		gqlClient: currentDropGQLClient("campaign-gql-drop", 12),
	})
	scheduler.snapshot = snapshotFromCampaigns(campaign)
	scheduler.wantedGames = []domain.Game{game}
	channel := domain.Channel{
		ID:    1,
		Login: "channel",
		Stream: &domain.Stream{
			BroadcastID:  1,
			Game:         &game,
			DropsEnabled: true,
		},
	}

	settleRounds(t, scheduler, channel, twitchReportTimeout)

	if !logs.contains("scheduler.drop_progress_polled") {
		t.Fatalf("GQL 轮询取得权威进度后应输出进度日志, 实际: %s", logs.String())
	}
	if !logs.contains("current_minutes=12") {
		t.Fatalf("进度日志应含轮询到的分钟数 12, 实际: %s", logs.String())
	}
}
