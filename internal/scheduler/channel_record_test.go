package scheduler

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
)

// 好频道短暂卡住后，先看有过进展的，不必等几个长期坏频道轮完
func TestRecoveredChannelIsRetriedBeforeStalledOnes(t *testing.T) {
	t.Parallel()
	for _, stalled := range []int64{1, 2, 3} {
		t.Run(fmt.Sprintf("坏频道%d", stalled), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const stuckAt = 10 * time.Hour
				backend := newPriorityBackend(stalled)
				backend.chain.minutes = 6000
				good := stalled + 1
				backend.channels[good] = liveChannel{game: apex, viewers: 10}
				backend.uncounted[good] = outage{from: stuckAt, to: stuckAt + 25*time.Minute}
				scheduler := backend.start(t)
				advanceClock(stuckAt)
				assertWatching(t, scheduler, good)

				// 停滞后先再试一个坏频道，隔满三个时限后等到下一次刷新就轮到它
				advanceClock(2*stallDecidedBy + 3*testStallTimeout + DefaultMaintenanceReload)
				assertWatching(t, scheduler, good)
			})
		})
	}
}

// 好频道先卡住，别的频道随后逐个停滞，恢复后先回到有过进展的，不看观众数和停滞先后
func TestChannelWithProgressIsRetriedBeforeOthers(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(*stallBackend){
		"普通活动不计进度": func(*stallBackend) {},
		"奖励活动拒绝播放": func(b *stallBackend) {
			b.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
				return append(campaignsFor(rust)(startedAt), rewardFor(startedAt, apex, 6000))
			}
			b.playbackFault = func(channelID int64, elapsed time.Duration) (int, error) {
				if b.uncounted[channelID].activeAt(elapsed) {
					return http.StatusForbidden, nil
				}
				return http.StatusOK, nil
			}
		},
	} {
		for _, stalled := range []int64{2, 5} {
			t.Run(fmt.Sprintf("%s坏频道%d", name, stalled), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					const stuckAt = 2 * time.Hour
					backend := newPriorityBackend(stalled)
					backend.chain.minutes = 6000
					good := stalled + 1
					backend.channels[good] = liveChannel{game: apex, viewers: 10}
					backend.uncounted[good] = outage{from: stuckAt, to: stuckAt + 12*time.Minute}
					for id := int64(1); id <= stalled; id++ {
						backend.update(id, func(channel *liveChannel) { channel.offline = true })
					}
					setup(backend)
					scheduler := backend.start(t)
					advanceClock(time.Hour)
					for id := int64(1); id <= stalled; id++ {
						backend.update(id, func(channel *liveChannel) { channel.offline = false })
					}
					advanceClock(stuckAt - backend.elapsed())
					assertWatching(t, scheduler, good)

					othersStalled := max(time.Duration(stalled)*stallDecidedBy, 3*testStallTimeout)
					advanceClock(stallDecidedBy + othersStalled + DefaultMaintenanceReload)
					assertWatching(t, scheduler, good)
				})
			})
		}
	}
}

// 坏频道只能挂奖励活动，好频道恢复后仍先回到好频道，不用等奖励挂满
func TestRewardProgressDoesNotOutrankRecoveredChannel(t *testing.T) {
	t.Parallel()
	const good = 2
	for name, test := range map[string]struct {
		stuck outage
		setup func(*stallBackend, outage)
		away  outage // 好频道下播
	}{
		"短暂拒绝播放": {
			stuck: outage{from: time.Hour, to: 72 * time.Minute},
			setup: func(b *stallBackend, stuck outage) {
				b.usherStatus = func(channelID int64, elapsed time.Duration) int {
					if channelID == good && stuck.activeAt(elapsed) {
						return http.StatusForbidden
					}
					return http.StatusOK
				}
			},
		},
		"下播回来又不计进度": {
			stuck: outage{from: 2 * time.Hour, to: 132 * time.Minute},
			setup: func(b *stallBackend, stuck outage) { b.uncounted[good] = stuck },
			away:  outage{from: time.Hour, to: 2 * time.Hour},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newPriorityBackend(1)
				backend.chain.minutes = 150
				backend.channels[good] = liveChannel{game: apex, viewers: 2000}
				backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
					return append(campaignsFor(apex, rust)(startedAt), rewardFor(startedAt, apex, 240))
				}
				test.setup(backend, test.stuck)
				scheduler := backend.start(t)
				if test.away.to > 0 {
					for _, at := range []time.Duration{test.away.from, test.away.to} {
						advanceClock(at - backend.elapsed())
						backend.update(good, func(channel *liveChannel) { channel.offline = test.away.activeAt(at) })
						scheduler.Reload()
					}
				}

				advanceClock(test.stuck.to - backend.elapsed())
				before := backend.minutes("campaign-apex")
				advanceClock(3*testStallTimeout + DefaultMaintenanceReload)
				assertWatching(t, scheduler, good)
				if backend.minutes("campaign-apex") == before {
					t.Fatalf("好频道恢复后普通活动应继续有进度\n%s", backend.logs)
				}
			})
		})
	}
}

// 没试过的仍排在有过进展但停滞了的前面
func TestUntriedChannelComesBeforeStalledOneWithProgress(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const stuckAt = time.Hour
		backend := newPriorityBackend(0)
		backend.channels[1] = liveChannel{game: apex, viewers: 900}
		backend.channels[2] = liveChannel{game: apex, viewers: 10, offline: true}
		backend.uncounted[1] = outage{from: stuckAt, to: always.to}
		scheduler := backend.start(t)
		advanceClock(stuckAt + stallDecidedBy)
		assertWatching(t, scheduler, 100)

		// 停滞的频道到期后，两个频道在同一次刷新里一起可选
		advanceClock(3*testStallTimeout - 5*time.Minute)
		backend.update(2, func(channel *liveChannel) { channel.offline = false })
		advanceClock(DefaultMaintenanceReload - time.Minute)
		assertWatching(t, scheduler, 2)
	})
}

// 没停滞过的频道之间仍按观众数选，有过进展的不提前
func TestProgressDoesNotReorderUnstalledChannels(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(0)
		backend.channels = map[int64]liveChannel{
			1: {game: rust, viewers: 900, offline: true},
			2: {game: rust, viewers: 500},
			3: {game: apex, viewers: 100, offline: true},
		}
		scheduler := backend.start(t)
		advanceClock(30 * time.Minute)
		assertWatching(t, scheduler, 2)

		for _, id := range []int64{1, 3} {
			backend.update(id, func(channel *liveChannel) { channel.offline = false })
		}
		scheduler.Reload()
		advanceClock(30 * time.Second)
		assertWatching(t, scheduler, 3)
		backend.update(3, func(channel *liveChannel) { channel.offline = true })
		backend.pubsub.push(t, "video-playback-by-id.3", `{"type":"stream-down"}`)
		advanceClock(30 * time.Second)
		assertWatching(t, scheduler, 1)
	})
}

func TestStalledChannelIsStillAvoidedAfterRejoining(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(1)
		scheduler := backend.start(t)
		advanceClock(stallDecidedBy)
		assertWatching(t, scheduler, 100)

		for _, offline := range []bool{true, false} {
			backend.update(1, func(channel *liveChannel) { channel.offline = offline })
			scheduler.Reload()
			advanceClock(30 * time.Second)
			if _, tracked := scheduler.tracker.Channel(1); tracked == offline {
				t.Fatalf("下播后应移除、开播后应重新加入，实际在列表中：%t", tracked)
			}
		}
		assertWatching(t, scheduler, 100)
	})
}

func TestChannelRecordsAreForgottenWhenOutdated(t *testing.T) {
	t.Parallel()
	now := testTime()
	recent, outdated := now.Add(-channelRecordRetention+time.Hour), now.Add(-channelRecordRetention-time.Hour)
	scheduler := newTestScheduler(t, testSchedulerOptions{now: func() time.Time { return now }})
	scheduler.records = map[int64]channelRecord{
		1: {watchedAt: recent},
		2: {watchedAt: outdated},
	}
	if _, err := scheduler.handleInventoryFetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if kept := slices.Sorted(maps.Keys(scheduler.records)); !slices.Equal(kept, []int64{1}) {
		t.Fatalf("应只留下频道 1 的记录，实际 %v", kept)
	}
}
