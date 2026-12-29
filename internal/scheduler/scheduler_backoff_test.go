package scheduler

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPeriodicRefreshSurvivesDirectoryOutage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &pipelineBackend{directoryDelay: 5 * time.Second, directoryOutage: outage{to: 25 * time.Minute}}
		backend.start(t)

		const observed = 2 * time.Hour
		advanceClock(observed)

		refreshes := append(backend.requestTimes(&backend.refreshes), observed)
		maxGap := DefaultMaintenanceReload + 2*DefaultErrorRetryDelay
		for index := 1; index < len(refreshes); index++ {
			if gap := refreshes[index] - refreshes[index-1]; gap > maxGap {
				t.Fatalf("库存刷新中断了 %s，超过 %s，刷新时刻: %v", gap, maxGap, refreshes)
			}
		}
		if backend.heartbeatsSince(popularChannelID, 27*time.Minute) == 0 {
			t.Fatal("目录恢复后应继续观看")
		}
	})
}

func TestInventoryOutageStillSwitchesToLiveChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &pipelineBackend{refreshOutage: outage{from: 15 * time.Minute, to: 50 * time.Minute}}
		scheduler := backend.start(t)

		advanceClock(30*time.Minute + 10*time.Second)
		offlineAt := backend.elapsed()
		if backend.heartbeatsSince(popularChannelID, offlineAt-time.Minute) == 0 {
			t.Fatal("库存刷新失败期间应继续观看当前频道")
		}
		backend.takeOffline(popularChannelID)
		advanceClock(15 * time.Minute)
		if got := backend.heartbeatsSince(backupChannelID, offlineAt); got < 40 {
			t.Fatalf("当前频道下播后应改看另一个在播频道，实际心跳 %d 次", got)
		}
		status := scheduler.StatusSnapshot()
		if failedAt := backend.startedAt.Add(20 * time.Minute); status.LastError == "" || !status.ErrorSince.Equal(failedAt) {
			t.Fatalf("故障期间换台不应影响错误状态: LastError=%q ErrorSince=%v want=%v", status.LastError, status.ErrorSince, failedAt)
		}

		advanceClock(30 * time.Minute)
		if status := scheduler.StatusSnapshot(); status.LastError != "" || !status.ErrorSince.IsZero() {
			t.Fatalf("库存恢复后应清除错误状态: LastError=%q ErrorSince=%v", status.LastError, status.ErrorSince)
		}
		refreshes := backend.requestTimes(&backend.refreshes)
		if last := refreshes[len(refreshes)-2:]; !slices.Equal(last, []time.Duration{50 * time.Minute, 70 * time.Minute}) {
			t.Fatalf("库存恢复后应按周期刷新: %v", refreshes)
		}
	})
}

func TestPendingRefreshDoesNotDelaySwitch(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		refreshDelay time.Duration
		requestAfter time.Duration
	}{
		"退避期间请求刷新":   {requestAfter: 10 * time.Second},
		"刷新执行期间请求刷新": {refreshDelay: 30 * time.Second, requestAfter: 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &pipelineBackend{refreshDelay: test.refreshDelay, refreshOutage: outage{from: 15 * time.Minute, to: time.Hour}}
				scheduler := backend.start(t)

				refreshAt := test.refreshDelay + DefaultMaintenanceReload
				advanceClock(refreshAt + test.requestAfter)
				scheduler.Reload()
				advanceClock(test.refreshDelay + 10*time.Second)
				if status := scheduler.StatusSnapshot(); status.LastError == "" || status.WatchingChannelID != popularChannelID {
					t.Fatalf("前置条件: 应在刷新失败后继续观看: LastError=%q watching=%d", status.LastError, status.WatchingChannelID)
				}
				backend.takeOffline(popularChannelID)
				synctest.Wait()
				if watching := scheduler.WatchingChannelID(); watching != backupChannelID {
					t.Fatalf("当前频道下播后应立即换台: got=%d want=%d", watching, backupChannelID)
				}

				retryAt := refreshAt + test.refreshDelay + DefaultErrorRetryDelay
				advanceClock(retryAt - backend.elapsed())
				if refreshes := backend.requestTimes(&backend.refreshes); !slices.Equal(refreshes, []time.Duration{0, refreshAt, retryAt}) {
					t.Fatalf("刷新应等到重试时执行: got=%v want=%v", refreshes, []time.Duration{0, refreshAt, retryAt})
				}
			})
		})
	}
}

func TestRequestsDuringBackoffWaitForRetry(t *testing.T) {
	t.Parallel()
	const failAt = 10 * time.Minute
	for name, test := range map[string]struct {
		refreshDelay    time.Duration
		refreshOutage   outage
		directoryOutage outage
		triggers        []time.Duration
		reloadAfter     []time.Duration
		wantRefreshes   []time.Duration
		wantDirectory   []time.Duration
	}{
		"库存刷新失败后又请求刷新": {
			refreshOutage: outage{from: failAt, to: time.Hour},
			reloadAfter:   []time.Duration{10 * time.Second, 20 * time.Second},
			wantRefreshes: []time.Duration{0, failAt, failAt + time.Minute, failAt + 2*time.Minute},
			wantDirectory: []time.Duration{0},
		},
		"频道拉取失败后请求刷新": {
			directoryOutage: outage{from: failAt, to: time.Hour},
			reloadAfter:     []time.Duration{10 * time.Second, 20 * time.Second},
			wantRefreshes:   []time.Duration{0, failAt, failAt + time.Minute},
			wantDirectory:   []time.Duration{0, failAt, failAt + time.Minute, failAt + 2*time.Minute},
		},
		"请求刷新后又到维护触发点": {
			refreshOutage: outage{from: failAt, to: time.Hour},
			reloadAfter:   []time.Duration{10 * time.Second},
			triggers:      []time.Duration{failAt + 30*time.Second},
			wantRefreshes: []time.Duration{0, failAt, failAt + time.Minute, failAt + 2*time.Minute},
			wantDirectory: []time.Duration{0, failAt + 30*time.Second},
		},
		"刷新执行期间请求刷新又到维护触发点": {
			refreshDelay:  30 * time.Second,
			refreshOutage: outage{from: failAt, to: time.Hour},
			reloadAfter:   []time.Duration{10 * time.Second},
			triggers:      []time.Duration{failAt + 20*time.Second},
			wantRefreshes: []time.Duration{0, failAt, failAt + 90*time.Second},
			wantDirectory: []time.Duration{30 * time.Second, failAt + 30*time.Second},
		},
		"频道拉取失败后请求刷新又到维护触发点": {
			directoryOutage: outage{from: failAt, to: time.Hour},
			reloadAfter:     []time.Duration{10 * time.Second},
			triggers:        []time.Duration{failAt + 30*time.Second},
			wantRefreshes:   []time.Duration{0, failAt, failAt + time.Minute},
			wantDirectory:   []time.Duration{0, failAt, failAt + time.Minute, failAt + 2*time.Minute},
		},
		"库存刷新和频道拉取都在退避": {
			refreshOutage:   outage{from: failAt, to: time.Hour},
			directoryOutage: outage{from: failAt, to: time.Hour},
			triggers:        []time.Duration{failAt + 30*time.Second},
			wantRefreshes:   []time.Duration{0, failAt, failAt + 90*time.Second, failAt + 150*time.Second},
			wantDirectory:   []time.Duration{0, failAt + 30*time.Second, failAt + 90*time.Second, failAt + 150*time.Second},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &pipelineBackend{
					refreshDelay:    test.refreshDelay,
					refreshOutage:   test.refreshOutage,
					directoryOutage: test.directoryOutage,
					triggers:        test.triggers,
				}
				scheduler := backend.start(t)

				advanceClock(failAt)
				scheduler.Reload()
				for _, delay := range test.reloadAfter {
					advanceClock(delay)
					scheduler.Reload()
				}
				advanceClock(failAt + 170*time.Second - backend.elapsed())

				if refreshes := backend.requestTimes(&backend.refreshes); !slices.Equal(refreshes, test.wantRefreshes) {
					t.Errorf("库存请求时刻不匹配: got=%v want=%v", refreshes, test.wantRefreshes)
				}
				if queries := backend.requestTimes(&backend.directoryQueries); !slices.Equal(queries, test.wantDirectory) {
					t.Errorf("频道目录请求时刻不匹配: got=%v want=%v", queries, test.wantDirectory)
				}
			})
		})
	}
}

func TestFailedDirectoryQueryIsRetriedDuringInventoryOutage(t *testing.T) {
	t.Parallel()
	const failAt = 10 * time.Minute
	for name, test := range map[string]struct {
		reload        bool
		triggers      []time.Duration
		wantRefreshes []time.Duration
	}{
		"刷新后频道拉取失败": {
			reload:        true,
			wantRefreshes: []time.Duration{0, failAt, failAt + time.Minute, failAt + 2*time.Minute},
		},
		"维护触发点的频道拉取失败，退避期间又到触发点": {
			triggers:      []time.Duration{failAt, failAt + 20*time.Second},
			wantRefreshes: []time.Duration{0, failAt + time.Minute, failAt + 2*time.Minute},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &pipelineBackend{
					directoryOutage: outage{from: failAt, to: failAt + 30*time.Second},
					refreshOutage:   outage{from: failAt + 30*time.Second, to: failAt + 90*time.Second},
					triggers:        test.triggers,
				}
				scheduler := backend.start(t)

				advanceClock(failAt)
				if test.reload {
					scheduler.Reload()
				}
				advanceClock(10 * time.Second)
				backend.takeOffline(popularChannelID)
				advanceClock(30 * time.Second)
				scheduler.Reload()

				// 库存刷新失败后，频道清理和拉取仍要执行
				advanceClock(25 * time.Second)
				channels := scheduler.StatusSnapshot().Channels
				if len(channels) != 1 || channels[0].ID != backupChannelID || scheduler.WatchingChannelID() != backupChannelID {
					t.Fatalf("应清掉下播的频道并观看在播频道: watching=%d channels=%v", scheduler.WatchingChannelID(), channels)
				}
				if status := scheduler.StatusSnapshot(); !strings.Contains(status.LastError, "刷新 inventory 失败") {
					t.Fatalf("前置条件: 库存刷新应仍在失败: %q", status.LastError)
				}

				advanceClock(time.Minute)
				if refreshes := backend.requestTimes(&backend.refreshes); !slices.Equal(refreshes, test.wantRefreshes) {
					t.Errorf("库存请求时刻不匹配: got=%v want=%v", refreshes, test.wantRefreshes)
				}
				wantDirectory := []time.Duration{0, failAt, failAt + time.Minute, failAt + 2*time.Minute}
				if queries := backend.requestTimes(&backend.directoryQueries); !slices.Equal(queries, wantDirectory) {
					t.Errorf("频道目录请求时刻不匹配: got=%v want=%v", queries, wantDirectory)
				}
				if status := scheduler.StatusSnapshot(); status.LastError != "" {
					t.Errorf("全部恢复后应清除错误状态: %q", status.LastError)
				}
			})
		})
	}
}

func TestErrorSinceSurvivesRefreshDuringDirectoryOutage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const failAt, recoverAt = 20 * time.Minute, 65*time.Minute + 30*time.Second
		backend := &pipelineBackend{
			directoryOutage: outage{from: failAt, to: recoverAt},
			refreshOutage:   outage{from: 55 * time.Minute, to: recoverAt},
		}
		scheduler := backend.start(t)

		advanceClock(failAt)
		if status := scheduler.StatusSnapshot(); !strings.Contains(status.LastError, "GameDirectory") {
			t.Fatalf("应记录频道拉取的错误: %q", status.LastError)
		}
		for backend.elapsed() < recoverAt {
			if status := scheduler.StatusSnapshot(); status.LastError == "" || !status.ErrorSince.Equal(backend.startedAt.Add(failAt)) {
				t.Fatalf("%s: 频道拉取持续失败时错误状态不应重置: LastError=%q ErrorSince=%v", backend.elapsed(), status.LastError, status.ErrorSince)
			}
			advanceClock(5 * time.Second)
		}
		if refreshes := backend.requestTimes(&backend.refreshes); len(refreshes) < 4 || refreshes[2] >= 45*time.Minute {
			t.Fatalf("故障期间应按周期刷新库存: %v", refreshes)
		}

		advanceClock(time.Minute)
		if status := scheduler.StatusSnapshot(); status.LastError != "" || !status.ErrorSince.IsZero() {
			t.Fatalf("恢复后应清除错误状态: LastError=%q ErrorSince=%v", status.LastError, status.ErrorSince)
		}
	})
}
