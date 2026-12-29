package scheduler

import (
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/watch"
)

const (
	streamStateTopic  = "video-playback-by-id.1"
	streamUpdateTopic = "broadcast-settings-update.1"
	streamUp          = `{"type":"stream-up"}`
	streamDown        = `{"type":"stream-down"}`
)

// 查询的数据比事件滞后：频道 1 的事件先到，后端一分钟后才返回变化后的状态
func TestQueriesLaggingBehindEventsAreNotTrusted(t *testing.T) {
	t.Parallel()

	const trigger, lag = 10 * time.Minute, time.Minute
	restricted := func(startedAt time.Time) []domain.CampaignSpec {
		return append(campaignsFor(apex)(startedAt), restrictedCampaign(startedAt, 24*time.Hour, 1))
	}
	goOffline := func(channel *liveChannel) { channel.offline = true }
	keep := func(*liveChannel) {}

	type event struct {
		at     time.Duration
		topic  string
		change func(*liveChannel)
	}
	for name, test := range map[string]struct {
		campaigns   func(time.Time) []domain.CampaignSpec
		secondGame  domain.Game
		before      func(*liveChannel)
		events      []event
		message     string
		unlistedAt  time.Duration
		slowBy      time.Duration
		wantWatched int64
	}{
		"掉出目录的当前频道在拉取途中下播": {
			campaigns: campaignsFor(rust), secondGame: rust, unlistedAt: trigger - time.Minute,
			events:  []event{{trigger + 2*time.Second, streamStateTopic, goOffline}},
			message: streamDown, wantWatched: 2,
		},
		"限定频道在维护触发点前下播": {
			campaigns: restricted, secondGame: apex,
			events:  []event{{trigger - 5*time.Second, streamStateTopic, goOffline}},
			message: streamDown, wantWatched: 2,
		},
		"下播后目录仍列着它": {
			campaigns: campaignsFor(rust, apex), secondGame: apex,
			events:  []event{{trigger - 5*time.Second, streamStateTopic, goOffline}},
			message: streamDown, wantWatched: 2,
		},
		"下播后目录很慢才返回": {
			campaigns: campaignsFor(rust, apex), secondGame: apex, slowBy: 75 * time.Second,
			events:  []event{{trigger - 50*time.Second, streamStateTopic, goOffline}},
			message: streamDown, wantWatched: 2,
		},
		"开播后批量查询仍返回离线": {
			campaigns: restricted, secondGame: apex, before: goOffline,
			events:  []event{{trigger - 30*time.Second, streamStateTopic, func(channel *liveChannel) { channel.offline = false }}},
			message: streamUp, wantWatched: 1,
		},
		"换游戏后目录仍列着它": {
			campaigns: campaignsFor(rust), secondGame: rust,
			events:  []event{{trigger - 30*time.Second, streamUpdateTopic, func(channel *liveChannel) { channel.game = apex }}},
			message: `{}`, wantWatched: 2,
		},
		"改标题 110 秒后换游戏": {
			campaigns: campaignsFor(rust), secondGame: rust,
			events: []event{
				{trigger + time.Minute, streamUpdateTopic, keep},
				{trigger + time.Minute + 110*time.Second, streamUpdateTopic, func(channel *liveChannel) { channel.game = apex }},
			},
			message: `{}`, wantWatched: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &channelBackend{
					campaigns: test.campaigns,
					channels:  map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: test.secondGame, viewers: 500}},
					triggers:  []time.Duration{trigger},

					directoryDelay: test.slowBy,
				}
				scheduler := backend.newScheduler(t)
				if test.before != nil {
					backend.update(1, test.before)
				}
				startScheduler(t, scheduler)

				if test.unlistedAt > 0 {
					advanceClock(test.unlistedAt)
					backend.update(1, func(channel *liveChannel) { channel.unlisted = true })
				}
				for _, event := range test.events {
					advanceClock(event.at - backend.elapsed())
					backend.pubsub.push(t, event.topic, test.message)
					time.AfterFunc(lag, func() { backend.update(1, event.change) })
				}

				// 最后一个事件之后的复核要查直播信息和可推进的活动两次
				advanceClock(watch.DefaultOnlineDelay + 2*singleQueryDuration + test.slowBy)
				assertWatching(t, scheduler, test.wantWatched)
			})
		})
	}
}

func TestChannelWithoutDropsStaysUnwatchedAfterRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const rewardEnd = 30 * time.Minute
		backend := &channelBackend{
			triggers: []time.Duration{rewardEnd},
			campaigns: func(startedAt time.Time) []domain.CampaignSpec {
				reward := campaignSpec(startedAt, "campaign-reward", rust, startedAt.Add(-time.Hour), startedAt.Add(rewardEnd), nil)
				reward.IsRewardCampaign = true
				return append(campaignsFor(rust)(startedAt), reward)
			},
			channels: map[int64]liveChannel{1: {game: rust, viewers: 900, dropsDisabled: true}},
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(21 * time.Minute)
		backend.update(1, func(channel *liveChannel) { channel.offline = true })
		backend.pubsub.push(t, streamStateTopic, streamDown)
		advanceClock(time.Minute)
		backend.update(1, func(channel *liveChannel) { channel.offline = false })
		backend.pubsub.push(t, streamStateTopic, streamUp)
		advanceClock(watch.DefaultOnlineDelay + 2*singleQueryDuration)
		assertWatching(t, scheduler, 1)

		backend.update(2, func(channel *liveChannel) { *channel = liveChannel{game: rust, viewers: 500} })
		advanceClock(rewardEnd + time.Minute - backend.elapsed())
		assertWatching(t, scheduler, 2)
	})
}

func TestUnreachableChannelIsDroppedWithItsCampaign(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const restrictedEnd = 30 * time.Minute
		backend := &channelBackend{
			triggers: []time.Duration{restrictedEnd},
			campaigns: func(startedAt time.Time) []domain.CampaignSpec {
				return append(campaignsFor(rust)(startedAt), restrictedCampaign(startedAt, restrictedEnd, 1, 2))
			},
			channels:      map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: rust, unlisted: true}},
			channelOutage: map[string]outage{"2": {to: time.Hour}},
		}
		startScheduler(t, backend.newScheduler(t))

		advanceClock(restrictedEnd - time.Minute)
		backend.assertSubscribed(t, 1, 2)
		advanceClock(2 * time.Minute)
		backend.assertSubscribed(t, 1)
	})
}

func TestRemovedChannelStaysUntrustedWhenListedAgain(t *testing.T) {
	t.Parallel()

	const downAt, firstFetch, secondFetch = 10 * time.Minute, 10*time.Minute + 5*time.Second, 11 * time.Minute
	for name, recover := range map[string]func(*testing.T, *channelBackend){
		"之后又被目录列出": func(_ *testing.T, backend *channelBackend) {
			advanceClock(secondFetch + DefaultMaintenanceReload + time.Minute - backend.elapsed())
		},
		"重新开播后收到观众数": func(t *testing.T, backend *channelBackend) {
			backend.pubsub.push(t, streamStateTopic, `{"type":"viewcount","viewers":900}`)
			advanceClock(downAt + watch.DefaultOnlineDelay + 2*singleQueryDuration - backend.elapsed())
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &channelBackend{
					campaigns: campaignsFor(rust, apex),
					channels:  map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: apex, viewers: 500}},
					triggers:  []time.Duration{firstFetch, secondFetch},
				}
				scheduler := startScheduler(t, backend.newScheduler(t))

				advanceClock(downAt)
				assertWatching(t, scheduler, 1)
				backend.pubsub.push(t, streamStateTopic, streamDown)
				backend.update(1, func(channel *liveChannel) { channel.unlisted = true })
				advanceClock(secondFetch - time.Second - backend.elapsed())
				assertWatching(t, scheduler, 2)
				backend.assertSubscribed(t, 2)

				// 滞后的目录又列出它，重新加入后仍按离线处理
				backend.update(1, func(channel *liveChannel) { channel.unlisted = false })
				advanceClock(10 * time.Second)
				backend.assertSubscribed(t, 1, 2)
				assertWatching(t, scheduler, 2)

				recover(t, backend)
				assertWatching(t, scheduler, 1)
			})
		})
	}
}

func TestFrequentSettingsChangesDoNotBlockRechecks(t *testing.T) {
	t.Parallel()

	const changeAt, interval = 5 * time.Minute, time.Minute
	restricted := func(startedAt time.Time) []domain.CampaignSpec {
		return []domain.CampaignSpec{restrictedCampaign(startedAt, 72*time.Hour, 1)}
	}
	for name, test := range map[string]struct {
		campaigns   func(time.Time) []domain.CampaignSpec
		streamStart bool
		firstEvent  time.Duration
		within      time.Duration
		wantWatched int64
	}{
		"唯一的限定频道开播后": {
			campaigns: restricted, streamStart: true, firstEvent: changeAt,
			within: watch.DefaultOnlineDelay + 2*singleQueryDuration, wantWatched: 1,
		},
		"唯一的限定频道开播前后": {
			campaigns: restricted, streamStart: true, firstEvent: changeAt - interval,
			within: 2 * watch.DefaultOnlineDelay, wantWatched: 1,
		},
		"当前频道换游戏前后": {
			campaigns: campaignsFor(rust), firstEvent: changeAt - interval,
			within: 2 * watch.DefaultOnlineDelay, wantWatched: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &channelBackend{
					campaigns: test.campaigns,
					channels:  map[int64]liveChannel{1: {game: rust, viewers: 900, offline: test.streamStart}, 2: {game: rust, viewers: 500}},
				}
				scheduler := startScheduler(t, backend.newScheduler(t))
				time.AfterFunc(changeAt, func() {
					if test.streamStart {
						backend.pubsub.push(t, streamStateTopic, streamUp)
					}
				})
				// 查询能看到变化比事件晚一分钟
				time.AfterFunc(changeAt+interval, func() {
					backend.update(1, func(channel *liveChannel) {
						if test.streamStart {
							channel.offline = false
						} else {
							channel.game = apex
						}
					})
				})

				advanceClock(test.firstEvent)
				for deadline := changeAt + test.within; backend.elapsed() < deadline; {
					backend.pubsub.push(t, streamUpdateTopic, `{}`)
					advanceClock(min(interval, deadline-backend.elapsed()))
				}
				assertWatching(t, scheduler, test.wantWatched)
			})
		})
	}
}
