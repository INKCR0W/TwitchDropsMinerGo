package scheduler

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// flap 让频道 1 反复上下播一天，每次都刷新库存
func (b *stallBackend) flap(scheduler *Scheduler, online, offline time.Duration) {
	for b.elapsed() < 24*time.Hour {
		advanceClock(online)
		b.update(1, func(channel *liveChannel) { channel.offline = true })
		scheduler.Reload()
		advanceClock(offline)
		b.update(1, func(channel *liveChannel) { channel.offline = false })
		scheduler.Reload()
	}
}

// 优先游戏的频道全坏时，每次再试之间让出三个时限给其他游戏
func TestRetriesLeaveTimeForOtherGames(t *testing.T) {
	t.Parallel()
	for _, stalled := range []int64{10, 20} {
		t.Run(fmt.Sprintf("坏频道%d", stalled), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newPriorityBackend(stalled)
				backend.chain.minutes = 6000
				scheduler := backend.start(t)

				watchedOtherSince := func() time.Duration {
					for scheduler.WatchingChannelID() != 100 {
						advanceClock(30 * time.Second)
					}
					return backend.elapsed()
				}
				advanceClock(time.Duration(stalled) * testStallTimeout)
				for !backend.logs.contains("repeated=true") {
					advanceClock(30 * time.Second)
				}
				for range 8 {
					since := watchedOtherSince()
					for scheduler.WatchingChannelID() == 100 {
						advanceClock(30 * time.Second)
					}
					// 间隔满后要等下一次刷新才重新选台
					if watched := backend.elapsed() - since; watched < 3*testStallTimeout-time.Minute || watched > 3*testStallTimeout+DefaultMaintenanceReload+time.Minute {
						t.Fatalf("两次再试之间应让出约 %s，实际 %s\n%s", 3*testStallTimeout, watched, backend.logs)
					}
				}
			})
		})
	}
}

// 再试失败后的间隔只管停滞过的频道
func TestUntriedChannelIsWatchedBetweenRetries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(4)
		backend.channels[5] = liveChannel{game: apex, viewers: 10, offline: true}
		scheduler := backend.start(t)
		for !backend.logs.contains("repeated=true") {
			advanceClock(30 * time.Second)
		}
		advanceClock(time.Minute)
		assertWatching(t, scheduler, 100)

		backend.update(5, func(channel *liveChannel) { channel.offline = false })
		scheduler.Reload()
		advanceClock(30 * time.Second)
		assertWatching(t, scheduler, 5)
	})
}

// 其他游戏逐个试坏频道时，优先游戏恢复了的频道到期后仍会很快再试
func TestPreferredChannelIsRetriedWhileOtherGameStalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(1)
		backend.uncounted[1] = outage{to: 15 * time.Minute}
		for id := int64(100); id < 120; id++ {
			backend.channels[id] = liveChannel{game: rust, viewers: int(900 - id)}
			backend.uncounted[id] = always
		}
		scheduler := backend.start(t)

		advanceClock(stallDecidedBy + 3*testStallTimeout + stallDecidedBy)
		assertWatching(t, scheduler, 1)
	})
}

// 所有频道都停滞过时按到期先后轮着试，恢复了的频道一轮之内就能轮到
func TestStalledChannelsTakeTurnsAcrossGames(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		stalled    int64
		recoversAt time.Duration
	}{{5, 2 * time.Hour}, {20, 4 * time.Hour}} {
		t.Run(fmt.Sprintf("坏频道%d", test.stalled), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newPriorityBackend(test.stalled)
				backend.uncounted[100] = outage{to: test.recoversAt}
				scheduler := backend.start(t)

				for backend.elapsed() < test.recoversAt+time.Duration(test.stalled+1)*stallDecidedBy {
					advanceClock(30 * time.Second)
					if backend.elapsed() > time.Minute && scheduler.WatchingChannelID() == 0 {
						t.Fatalf("不应停看\n%s", backend.logs)
					}
				}
				if backend.minutes("campaign-rust") == 0 {
					t.Fatalf("恢复了的频道一直没有轮到\n%s", backend.logs)
				}
				if switches, most := backend.switches(), int(backend.elapsed()/testStallTimeout)+1; switches > most {
					t.Fatalf("每个时限最多换一次台，实际开始观看 %d 次\n%s", switches, backend.logs)
				}
			})
		})
	}
}

// 不论时限多长、连续失败几次，都是三个时限后再试
func TestRetryIntervalDoesNotGrow(t *testing.T) {
	t.Parallel()
	for _, stallMinutes := range []int{5, 10, 60} {
		t.Run(fmt.Sprintf("时限%d", stallMinutes), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newPriorityBackend(1)
				backend.settings.WatchStallMinutes = stallMinutes
				backend.chain.minutes = 6000
				scheduler := backend.start(t)
				advanceClock(30 * time.Second)

				for range 5 {
					for scheduler.WatchingChannelID() == 1 {
						advanceClock(30 * time.Second)
					}
					assertWatching(t, scheduler, 100)
					leftAt := backend.elapsed()
					for scheduler.WatchingChannelID() == 100 {
						advanceClock(30 * time.Second)
					}
					want := 3 * time.Duration(stallMinutes) * time.Minute
					if got := backend.elapsed() - leftAt; got < want-time.Minute || got > want+DefaultMaintenanceReload+time.Minute {
						t.Fatalf("应在 %s 后的下一次刷新时再试，实际过了 %s\n%s", want, got, backend.logs)
					}
				}
			})
		})
	}
}

// 坏频道每次没看满时限就下播一会，也不能占着大部分时间
func TestInterruptedChannelStillGivesWay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(1)
		backend.pushes, backend.chain.minutes = true, 6000
		scheduler := backend.start(t)

		backend.flap(scheduler, testStallTimeout-2*time.Minute, 2*time.Minute)
		if got := backend.minutes("campaign-rust"); got < 16*60 {
			t.Fatalf("正常的频道应占大部分时间，一天只挂了 %d 分钟\n%s", got, backend.logs)
		}
	})
}

// 正常的频道每次换走前都有一小段还没看到进展，多次累计起来也不能判成停滞
func TestInterruptedGoodChannelIsNotStalled(t *testing.T) {
	t.Parallel()
	for _, pushes := range []bool{true, false} {
		for _, online := range []time.Duration{20 * time.Second, 50 * time.Second, 90 * time.Second, 110 * time.Second, 150 * time.Second, 5*time.Minute + 50*time.Second} {
			t.Run(fmt.Sprintf("推送%t每次%s", pushes, online), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					backend := newPriorityBackend(0)
					backend.channels[1] = liveChannel{game: apex, viewers: 900}
					backend.pushes, backend.chain.minutes = pushes, 6000
					scheduler := backend.start(t)

					backend.flap(scheduler, online, time.Minute)
					if backend.minutes("campaign-apex") == 0 || backend.logs.contains(channelStalledLog) {
						t.Fatalf("正常的频道不应判停滞，挂了 %d 分钟\n%s", backend.minutes("campaign-apex"), backend.logs)
					}
				})
			})
		}
	}
}
