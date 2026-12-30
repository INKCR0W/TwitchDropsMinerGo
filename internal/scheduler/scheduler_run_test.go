package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/inventory"
)

func TestRunRetriesFirstRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		refreshErr := errors.New("temporary gql failure")
		var refreshCalls atomic.Int32
		scheduler := newTestScheduler(t, testSchedulerOptions{now: time.Now, refresher: &fakeRefresher{
			refreshFunc: func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
				if refreshCalls.Add(1) <= 2 {
					return inventory.Snapshot{}, refreshErr
				}
				return inventory.Snapshot{}, nil
			},
		}})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- scheduler.Run(ctx) }()

		for retries, wantFailed := range []bool{true, true, false} {
			synctest.Wait()
			calls, failed := int(refreshCalls.Load()), scheduler.StatusSnapshot().LastError != ""
			if calls != retries+1 || failed != wantFailed {
				t.Fatalf("重试 %d 次后不符: 刷新 %d 次，失败=%t", retries, calls, failed)
			}
			time.Sleep(DefaultErrorRetryDelay)
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("停机时不应返回错误: %v", err)
		}
		if state := scheduler.StatusSnapshot().State; state != StateExit {
			t.Fatalf("退出后状态应为 EXIT: %s", state)
		}
	})
}

func TestInterruptedRefreshClaimsDropsInSameRound(t *testing.T) {
	t.Parallel()
	// 库存刷新从 9m58s 持续到 10m3s
	const refreshAt = 9*time.Minute + 58*time.Second
	const interruptAt = refreshAt + 3*time.Second
	for name, test := range map[string]struct {
		progressFrozen bool
		triggers       []time.Duration
		wantWatching   int64
	}{
		"停滞换台":  {progressFrozen: true, wantWatching: backupChannelID},
		"维护触发点": {triggers: []time.Duration{interruptAt}, wantWatching: popularChannelID},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				logs := &logBuffer{}
				backend := &pipelineBackend{
					logger:         logs.logger(),
					refreshDelay:   5 * time.Second,
					claimableDrops: 1,
					claimableFrom:  time.Minute,
					progressFrozen: test.progressFrozen,
					triggers:       test.triggers,
				}
				scheduler := backend.start(t)

				advanceClock(refreshAt)
				scheduler.Reload()
				advanceClock(interruptAt - refreshAt)
				if stalled := logs.contains(channelStalledLog); stalled != test.progressFrozen {
					t.Fatalf("前置条件: 刷新期间的停滞判定不匹配: got=%t want=%t", stalled, test.progressFrozen)
				}
				advanceClock(2 * time.Second)
				if claims := backend.requestTimes(&backend.claims); len(claims) != 1 {
					t.Fatalf("刷新被打断后仍应在本轮认领: %v", claims)
				}
				advanceClock(8 * time.Second)
				if watching := scheduler.WatchingChannelID(); watching != test.wantWatching {
					t.Fatalf("观看频道不匹配: got=%d want=%d", watching, test.wantWatching)
				}
			})
		})
	}
}

func TestChannelOnlineBeforeIdleIsWatched(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		channelID int64
		inBackoff bool
	}{
		"其他频道上线":      {channelID: backupChannelID},
		"原频道重新上线":     {channelID: popularChannelID},
		"退避期间上线并请求刷新": {channelID: backupChannelID, inBackoff: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var scheduler *Scheduler
				backend := &pipelineBackend{refreshOutage: outage{from: time.Minute, to: time.Hour}}
				inserted := false
				backend.logger = slog.New(&logHook{Handler: slog.NewTextHandler(io.Discard, nil), message: "scheduler.no_watchable_channel", run: func() {
					inserted = true
					if test.inBackoff {
						scheduler.Reload()
					}
					backend.bringOnline(test.channelID)
				}})
				scheduler = backend.start(t)

				if test.inBackoff {
					advanceClock(time.Minute)
					scheduler.Reload()
					synctest.Wait()
				}
				backend.takeOffline(backupChannelID)
				backend.takeOffline(popularChannelID)
				synctest.Wait()
				if !inserted {
					t.Fatal("前置条件: 没有在选频道途中插入上线事件")
				}
				if watching := scheduler.WatchingChannelID(); watching != test.channelID {
					t.Fatalf("进入 IDLE 前上线的频道应被观看: got=%d want=%d", watching, test.channelID)
				}
			})
		})
	}
}

func TestSelectedChannelOfflineBeforeWatchIsReplaced(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &pipelineBackend{}
		scheduler := backend.start(t)
		advanceClock(30 * time.Second)

		// 主循环选中频道后、开始观看前，频道下播
		backend.takeOffline(backupChannelID)
		scheduler.watch(backupChannelID)
		synctest.Wait()

		if watching := scheduler.WatchingChannelID(); watching != popularChannelID {
			t.Fatalf("应改看仍在播的频道: got=%d want=%d", watching, popularChannelID)
		}
	})
}

func TestChannelOfflineDuringRefreshIsReplacedAfterwards(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const refreshDelay = 30 * time.Second
		backend := &pipelineBackend{refreshDelay: refreshDelay}
		scheduler := backend.start(t)

		advanceClock(time.Minute)
		scheduler.Reload()
		advanceClock(time.Second)
		backend.takeOffline(popularChannelID)
		advanceClock(DefaultWatchInterval)
		if watching := scheduler.WatchingChannelID(); watching != 0 {
			t.Fatalf("刷新期间频道下播应先停看: got=%d", watching)
		}
		advanceClock(refreshDelay - DefaultWatchInterval)
		if watching := scheduler.WatchingChannelID(); watching != backupChannelID {
			t.Fatalf("刷新完成后应换到在播频道: got=%d want=%d", watching, backupChannelID)
		}
	})
}

func TestSlowClaimRoundStillStartsWatching(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// 每个认领都等到 30 秒上限，一轮共 25 分钟，长于刷新周期
		backend := &pipelineBackend{claimableDrops: 50, claimDelay: time.Hour}
		backend.start(t)

		advanceClock(70 * time.Minute)

		const round = 25 * time.Minute
		if refreshes := backend.requestTimes(&backend.refreshes); !slices.Equal(refreshes, []time.Duration{0, round, 2 * round}) {
			t.Fatalf("应在上一轮走完后再刷新: %v", refreshes)
		}
		if got := backend.heartbeatsSince(popularChannelID, round); got < 100 {
			t.Fatalf("每轮都应走到选频道并持续观看，实际心跳 %d 次", got)
		}
	})
}
