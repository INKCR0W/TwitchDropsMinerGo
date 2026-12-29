package scheduler

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
)

func TestChannelIsKeptAfterRewardOnlyWithDrops(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		dropsDisabled bool
		unlisted      bool
		rewardFirst   bool
		wantWatching  int64
	}{
		"未开启掉宝":            {dropsDisabled: true, wantWatching: 2},
		"未开启掉宝且提前掉出目录":     {dropsDisabled: true, unlisted: true, wantWatching: 2},
		"开启掉宝":             {wantWatching: 1},
		"开启掉宝且先查到不过滤的奖励目录": {rewardFirst: true, wantWatching: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const rewardEnd = 30 * time.Minute
				backend := &channelBackend{
					triggers: []time.Duration{rewardEnd},
					campaigns: func(startedAt time.Time) []domain.CampaignSpec {
						reward := campaignSpec(startedAt, "campaign-reward", rust, startedAt.Add(-time.Hour), startedAt.Add(rewardEnd), nil)
						reward.IsRewardCampaign = true
						campaigns := append(campaignsFor(rust)(startedAt), reward)
						if test.rewardFirst {
							slices.Reverse(campaigns)
						}
						return campaigns
					},
					channels: map[int64]liveChannel{1: {game: rust, viewers: 900, dropsDisabled: test.dropsDisabled}, 2: {game: rust, viewers: 500}},
				}
				scheduler := startScheduler(t, backend.newScheduler(t))

				advanceClock(10 * time.Minute)
				backend.update(1, func(channel *liveChannel) { channel.unlisted = test.unlisted })
				backend.pubsub.push(t, "broadcast-settings-update.1", `{}`)
				advanceClock(rewardEnd - 11*time.Minute)
				assertWatching(t, scheduler, 1)

				// 当前频道要查直播信息和可推进的活动两次
				advanceClock(time.Minute + directoryQueryDuration + 2*batchQueryDuration)
				assertWatching(t, scheduler, test.wantWatching)
			})
		})
	}
}

func TestRestrictedChannelIsWatchedWithoutDropsSwitch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const restrictedStart, rewardEnd = 70 * time.Minute, 90 * time.Minute
		backend := &channelBackend{
			triggers: []time.Duration{restrictedStart, rewardEnd},
			campaigns: func(startedAt time.Time) []domain.CampaignSpec {
				reward := campaignSpec(startedAt, "campaign-reward", rust, startedAt.Add(-time.Hour), startedAt.Add(rewardEnd), nil)
				reward.IsRewardCampaign = true
				restricted := restrictedCampaign(startedAt, 72*time.Hour, 1)
				restricted.StartsAt = startedAt.Add(restrictedStart)
				return []domain.CampaignSpec{reward, restricted}
			},
			channels: map[int64]liveChannel{1: {game: rust, viewers: 900, dropsDisabled: true}},
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(rewardEnd + time.Minute)
		assertWatching(t, scheduler, 1)
		if channel := trackedChannel(scheduler, 1); channel.Stream.DropsEnabled {
			t.Fatalf("奖励目录没有说明掉宝开关，不应变成开启: %+v", channel)
		}
	})
}

func TestSpecialCampaignIsWatchedAfterEarlierRecheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const campaignStart = 30 * time.Minute
		specialEvents := domain.Game{ID: domain.SpecialEventsGameID, Name: "Special Events"}
		backend := &channelBackend{
			triggers: []time.Duration{campaignStart},
			campaigns: func(startedAt time.Time) []domain.CampaignSpec {
				return []domain.CampaignSpec{campaignSpec(startedAt, "campaign-special", specialEvents, startedAt.Add(campaignStart), startedAt.Add(72*time.Hour), nil)}
			},
			channels:      map[int64]liveChannel{1: {game: specialEvents, viewers: 900}},
			reportsOffers: true,
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		// 活动开始前复核一次，那时可推进的活动里还没有它
		advanceClock(campaignStart - 5*time.Minute)
		backend.pubsub.push(t, "broadcast-settings-update.1", `{}`)
		advanceClock(5*time.Minute + time.Minute)
		assertWatching(t, scheduler, 1)
	})
}
