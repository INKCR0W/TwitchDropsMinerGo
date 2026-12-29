package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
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

// 进度查询失败、刷新又没查全频道上能推进的活动时，不能断定没有进展。Twitch 计的不一定是本地以为在挂的那个
func TestStallWaitsForIncompleteCampaigns(t *testing.T) {
	t.Parallel()
	const recoversAt, other = 3 * time.Hour, "another"
	for name, incomplete := range map[string][]string{
		"正在挂的活动没查全":    {"campaign-apex", other},
		"同游戏的另一个活动没查全": {"campaign-apex"},
	} {
		for _, stalled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/坏频道%t", name, stalled), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					backend := newPriorityBackend(0)
					backend.channels[1] = liveChannel{game: apex, viewers: 900}
					backend.channels[2] = liveChannel{game: apex, viewers: 800}
					backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
						return append(campaignsFor(apex, rust)(startedAt), campaignSpec(startedAt, other, apex, startedAt.Add(-time.Hour), startedAt.Add(72*time.Hour), nil))
					}
					if stalled {
						backend.uncounted[1] = always
					}
					backend.incomplete = incomplete
					backend.sessionOutage = outage{from: time.Second, to: recoversAt}
					backend.incompleteOutage = backend.sessionOutage
					scheduler := backend.start(t)

					advanceClock(recoversAt)
					assertWatching(t, scheduler, 1)
					backend.assertSwitches(t, 1)
					if got, most := backend.refreshes(), int(recoversAt/testStallTimeout)+2; got > most {
						t.Fatalf("持续没查全时最多应刷新 %d 次，实际 %d 次", most, got)
					}

					advanceClock(2 * stallDecidedBy)
					assertWatching(t, scheduler, map[bool]int64{false: 1, true: 2}[stalled])
				})
			})
		}
	}
}

// 时限比定时刷新的间隔长时，没查全的刷新不能打断计时，进度查询仍能确认坏频道没有进展
func TestIncompleteRefreshKeepsLongStallTimer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const stallMinutes = 60
		backend := newPriorityBackend(0)
		backend.settings.WatchStallMinutes = stallMinutes
		backend.channels[1] = liveChannel{game: apex, viewers: 900}
		backend.channels[2] = liveChannel{game: apex, viewers: 800}
		backend.uncounted[1] = always
		backend.incomplete = []string{"campaign-apex"}
		backend.incompleteOutage = outage{from: time.Second, to: always.to}
		scheduler := backend.start(t)

		advanceClock(stallMinutes*time.Minute + 5*time.Minute)
		assertWatching(t, scheduler, 2)
	})
}
