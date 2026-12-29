package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 进度查询一直失败时由库存刷新确认没有进度，坏频道照样逐个让位，好频道不受影响
func TestGoodChannelIsReachedWhileQueriesFail(t *testing.T) {
	t.Parallel()
	for _, pushes := range []bool{true, false} {
		for _, stalled := range []int64{0, 1, 2, 3} {
			t.Run(fmt.Sprintf("推送%t坏频道%d", pushes, stalled), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					backend := newPriorityBackend(stalled)
					backend.pushes = pushes
					backend.sessionOutage = always
					good := stalled + 1
					backend.channels[good] = liveChannel{game: apex, viewers: 10}
					scheduler := backend.start(t)

					advanceClock(time.Duration(stalled)*stallDecidedBy + time.Minute)
					assertWatching(t, scheduler, good)
					before, since := backend.refreshes(), backend.elapsed()
					advanceClock(5 * time.Hour)
					assertWatching(t, scheduler, good)
					backend.assertSwitches(t, int(good))
					if stalls := strings.Count(backend.logs.String(), channelStalledLog); stalls != int(stalled) {
						t.Fatalf("只有坏频道应判停滞，实际判了 %d 次\n%s", stalls, backend.logs)
					}

					interval := DefaultMaintenanceReload
					if !pushes {
						interval = testStallTimeout
					}
					if got, most := backend.refreshes()-before, int((backend.elapsed()-since)/interval)+1; got > most {
						t.Fatalf("好频道上最多应刷新 %d 次，实际 %d 次", most, got)
					}
				})
			})
		}
	}
}

// 查询和刷新都失败时没有依据下结论，任一个恢复后才判定，期间只按失败重试的间隔刷新
func TestStallWaitsForAnyAnswer(t *testing.T) {
	t.Parallel()
	const recoversAt = 40 * time.Minute
	for name, setup := range map[string]func(*stallBackend){
		"查询恢复": func(b *stallBackend) { b.sessionOutage.to, b.refreshOutage.to = recoversAt, always.to },
		"刷新恢复": func(b *stallBackend) { b.sessionOutage.to, b.refreshOutage.to = always.to, recoversAt },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				backend.uncounted = map[int64]outage{1: always}
				backend.sessionOutage.from, backend.refreshOutage.from = time.Minute, time.Minute
				setup(backend)
				scheduler := backend.start(t)

				advanceClock(recoversAt - time.Second)
				assertWatching(t, scheduler, 1)
				if got, most := backend.refreshes(), int(recoversAt/DefaultErrorRetryDelay); got > most {
					t.Fatalf("最多应刷新 %d 次，实际 %d 次", most, got)
				}
				advanceClock(2 * time.Minute)
				assertWatching(t, scheduler, 2)
			})
		})
	}
}

// 确认停滞的刷新很慢，期间收到了进度
func TestProgressDuringRefreshKeepsChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.pushes = true
		backend.sessionOutage = always
		backend.refreshDelay = 90 * time.Second
		recoversAt := backend.refreshDelay + testStallTimeout + time.Minute
		backend.uncounted = map[int64]outage{1: {to: recoversAt}}
		scheduler := backend.start(t)

		advanceClock(recoversAt)
		if refreshes := backend.refreshes(); refreshes != 2 {
			t.Fatalf("前置条件: 满时限后应正在刷新，实际刷新 %d 次\n%s", refreshes, backend.logs)
		}
		advanceClock(30 * time.Minute)
		assertWatching(t, scheduler, 1)
		backend.assertSwitches(t, 1)
	})
}
