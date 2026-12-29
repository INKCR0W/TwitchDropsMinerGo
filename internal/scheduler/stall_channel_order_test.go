package scheduler

import (
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
)

// newPriorityBackend 优先挂 Apex，它有 stalled 个不计进度的频道，编号从 1 开始；Rust 有频道 100
func newPriorityBackend(stalled int64) *stallBackend {
	backend := newStallBackend()
	backend.settings.PriorityMode = config.PriorityOnly
	backend.settings.Priority = []string{apex.Name, rust.Name}
	backend.campaigns = campaignsFor(apex, rust)
	backend.channels = map[int64]liveChannel{100: {game: rust, viewers: 500}}
	backend.uncounted = make(map[int64]outage)
	for id := int64(1); id <= stalled; id++ {
		backend.channels[id] = liveChannel{game: apex, viewers: int(900 - id)}
		backend.uncounted[id] = always
	}
	return backend
}

// 每个坏频道试一次就轮到好频道，先到期的坏频道不会插在没试过的前面
func TestGoodChannelIsReachedPastStalledOnes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		stalled      int64
		stallMinutes int
	}{{3, 10}, {10, 10}, {8, 60}} {
		for _, session := range []idleSession{noSession, unusableDrop} {
			t.Run(fmt.Sprintf("坏频道%d时限%d应答%d", test.stalled, test.stallMinutes, session), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					backend := newPriorityBackend(test.stalled)
					backend.settings.WatchStallMinutes = test.stallMinutes
					backend.idleSession = session
					good := test.stalled + 1
					backend.channels[good] = liveChannel{game: apex, viewers: 10}
					scheduler := backend.start(t)

					advanceClock(time.Duration(test.stalled)*(time.Duration(test.stallMinutes)*time.Minute+90*time.Second) + time.Minute)
					assertWatching(t, scheduler, good)
					advanceClock(5 * time.Hour)
					assertWatching(t, scheduler, good)
					backend.assertSwitches(t, int(good))
				})
			})
		}
	}
}

// 优先游戏的频道都在回避时看其他游戏，刷新查到没试过的频道就马上去看
func TestUntriedChannelIsWatchedAsSoonAsItAppears(t *testing.T) {
	t.Parallel()
	for _, stalled := range []int64{1, 3} {
		t.Run(fmt.Sprintf("停滞频道%d个", stalled), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newPriorityBackend(stalled)
				late := stalled + 1
				backend.channels[late] = liveChannel{game: apex, viewers: 10, offline: true}
				scheduler := backend.start(t)

				advanceClock(time.Duration(stalled) * stallDecidedBy)
				assertWatching(t, scheduler, 100)
				backend.update(late, func(channel *liveChannel) { channel.offline = false })
				scheduler.Reload()
				advanceClock(30 * time.Second)
				assertWatching(t, scheduler, late)
			})
		})
	}
}

// 限定频道回避到期后仍比同游戏的普通频道先看
func TestRestrictedChannelIsRetriedBeforeOthers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
			return append(campaignsFor(rust)(startedAt), restrictedCampaign(startedAt, 72*time.Hour, 1))
		}
		backend.uncounted = map[int64]outage{1: {to: 30 * time.Minute}}
		scheduler := backend.start(t)

		advanceClock(stallDecidedBy)
		assertWatching(t, scheduler, 2)
		advanceClock(DefaultMaintenanceReload)
		assertWatching(t, scheduler, 2)
		advanceClock(2 * DefaultMaintenanceReload)
		assertWatching(t, scheduler, 1)
	})
}

func TestPreferredGameComesBeforeRestrictedChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(0)
		backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
			return append(campaignsFor(apex)(startedAt), restrictedCampaign(startedAt, 72*time.Hour, 100))
		}
		backend.channels[1] = liveChannel{game: apex, viewers: 10}
		scheduler := backend.start(t)

		advanceClock(30 * time.Second)
		assertWatching(t, scheduler, 1)
	})
}

// 手动选中的频道停滞后也要回避，到期再试
func TestSelectedChannelIsAvoidedAfterStall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(0)
		backend.channels[1] = liveChannel{game: apex, viewers: 900}
		backend.uncounted[100] = always
		scheduler := backend.start(t)
		advanceClock(30 * time.Second)
		assertWatching(t, scheduler, 1)

		scheduler.SelectChannel(100)
		advanceClock(testStallTimeout - time.Minute)
		assertWatching(t, scheduler, 100)
		advanceClock(3 * time.Minute)
		assertWatching(t, scheduler, 1)
		advanceClock(25 * time.Minute)
		assertWatching(t, scheduler, 1)
		advanceClock(22 * time.Minute)
		assertWatching(t, scheduler, 100)
	})
}

// 能看的频道全出问题时不停看，恢复后马上有产出，期间也不频繁换台和刷新
func TestAllChannelsStalledKeepWatchingAndRecoverAtOnce(t *testing.T) {
	t.Parallel()
	const from = 65*time.Minute + 7*time.Second
	for name, fail := range map[string]func(*stallBackend, outage){
		"拒绝播放": func(b *stallBackend, down outage) {
			b.playbackFault = func(_ int64, elapsed time.Duration) (int, error) {
				if down.activeAt(elapsed) {
					return http.StatusForbidden, nil
				}
				return http.StatusOK, nil
			}
		},
		"不计进度": func(b *stallBackend, down outage) { b.frozen = map[string]outage{"campaign-rust": down} },
	} {
		for _, stallMinutes := range []int{10, 60} {
			for _, length := range []time.Duration{11 * time.Minute, 90 * time.Minute} {
				for _, count := range []int{1, 3} {
					t.Run(fmt.Sprintf("%s%s时限%d频道%d", name, length, stallMinutes, count), func(t *testing.T) {
						t.Parallel()
						synctest.Test(t, func(t *testing.T) {
							backend := newStallBackend()
							backend.settings.WatchStallMinutes = stallMinutes
							backend.channels = rustChannels(count)
							down := outage{from: from, to: from + length}
							fail(backend, down)
							scheduler := backend.start(t)

							advanceClock(from)
							before, refreshes, switches := backend.minutes("campaign-rust"), backend.refreshes(), backend.switches()
							for backend.elapsed() < down.to+2*time.Minute {
								advanceClock(30 * time.Second)
								if scheduler.WatchingChannelID() == 0 {
									t.Fatalf("还有能看的频道，不应停看\n%s", backend.logs)
								}
							}
							if minutes := backend.minutes("campaign-rust"); minutes == before {
								t.Fatalf("恢复两分钟后仍没有产出\n%s", backend.logs)
							}
							stalls := int(length.Minutes()) / stallMinutes
							if got := backend.switches() - switches; got > stalls {
								t.Fatalf("最多停滞 %d 次，实际换台 %d 次\n%s", stalls, got, backend.logs)
							}
							if got, regular := backend.refreshes()-refreshes, int(length/DefaultMaintenanceReload)+1; got > stalls+regular {
								t.Fatalf("最多停滞 %d 次，定时刷新 %d 次，实际刷新 %d 次\n%s", stalls, regular, got, backend.logs)
							}
						})
					})
				}
			}
		}
	}
}

func TestStalledChannelsYieldToAnyOtherWatchableChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(2)
		backend.channels[100] = liveChannel{game: rust, offline: true}
		scheduler := backend.start(t)

		advanceClock(25 * time.Minute)
		assertWatching(t, scheduler, 1)
		backend.update(100, func(channel *liveChannel) { channel.offline = false })
		advanceClock(stallDecidedBy)
		assertWatching(t, scheduler, 100)

		// 下播的频道不算能看，只剩回避中的就回到回避中的
		for _, id := range []int64{100, 1} {
			backend.update(id, func(channel *liveChannel) { channel.offline = true })
		}
		backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-down"}`)
		advanceClock(time.Minute)
		assertWatching(t, scheduler, 2)
		backend.update(2, func(channel *liveChannel) { channel.offline = true })
		advanceClock(time.Minute)
		assertWatching(t, scheduler, 0)
	})
}

func TestStalledChannelIsLeftWhileStepsFail(t *testing.T) {
	t.Parallel()
	down := outage{from: 5 * time.Minute, to: time.Hour}
	for name, setup := range map[string]func(*pipelineBackend){
		"刷新失败":   func(b *pipelineBackend) { b.refreshOutage = down },
		"查不到频道":  func(b *pipelineBackend) { b.directoryOutage = down },
		"刷新耗时很长": func(b *pipelineBackend) { b.refreshDelay = 40 * time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &pipelineBackend{progressFrozen: true}
				setup(backend)
				scheduler := backend.start(t)
				advanceClock(stallDecidedBy + backend.refreshDelay + DefaultErrorRetryDelay)
				assertWatching(t, scheduler, backupChannelID)
			})
		})
	}
}
