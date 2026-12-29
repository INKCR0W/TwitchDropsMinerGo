package scheduler

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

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
				for !backend.logs.contains("stall_count=2") {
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
		for !backend.logs.contains("stall_count=2") {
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

// 好频道短暂卡住后，先看最近停滞的，不必等几个长期坏频道轮完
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

// 回避从三个时限开始，连续停滞逐次加倍到上限，有进展后从头计
func TestAvoidanceDoublesUntilProgress(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const first = stallCooldownTrials * testStallTimeout
		var waits []time.Duration
		for wait := first; wait < maxStallCooldown; wait *= 2 {
			waits = append(waits, wait)
		}
		waits = append(waits, maxStallCooldown, maxStallCooldown, maxStallCooldown)

		// 每次停滞后到期再等下一次刷新，恢复排在这些再试之后，恢复后再留出一轮回避
		const perRetry = stallDecidedBy + DefaultMaintenanceReload
		recoversAt := perRetry
		for _, wait := range waits {
			recoversAt += wait + perRetry
		}
		stallsAgainAt := recoversAt + maxStallCooldown + 2*perRetry
		backend := newPriorityBackend(1)
		backend.chain.minutes = 6000
		backend.uncounted[1] = outage{to: recoversAt}
		backend.frozen = map[string]outage{"campaign-apex": {from: stallsAgainAt, to: always.to}}
		scheduler := backend.start(t)
		advanceClock(30 * time.Second)
		assertWatching(t, scheduler, 1)

		// retryAfter 返回离开频道 1 多久后回来
		retryAfter := func() time.Duration {
			for scheduler.WatchingChannelID() == 1 {
				advanceClock(30 * time.Second)
			}
			assertWatching(t, scheduler, 100)
			leftAt := backend.elapsed()
			for scheduler.WatchingChannelID() == 100 {
				advanceClock(30 * time.Second)
			}
			return backend.elapsed() - leftAt
		}
		assertRetryAfter := func(waits ...time.Duration) {
			t.Helper()
			for _, want := range waits {
				if got := retryAfter(); got < want-time.Minute || got > want+DefaultMaintenanceReload+time.Minute {
					t.Fatalf("应在 %s 后的下一次刷新时再试，实际过了 %s\n%s", want, got, backend.logs)
				}
			}
		}

		assertRetryAfter(waits...)
		advanceClock(stallsAgainAt - backend.elapsed())
		assertWatching(t, scheduler, 1)
		assertRetryAfter(waits[:2]...)
	})
}

func TestAvoidanceIsCapped(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		count   int
		timeout time.Duration
	}{{count: 1, timeout: maxStallCooldown}, {count: 200, timeout: 10 * time.Minute}} {
		if avoided := (channelStall{count: test.count}).cooldown(test.timeout); avoided != maxStallCooldown {
			t.Fatalf("时限 %s、连续停滞 %d 次应回避 %s，实际 %s", test.timeout, test.count, maxStallCooldown, avoided)
		}
	}
}
