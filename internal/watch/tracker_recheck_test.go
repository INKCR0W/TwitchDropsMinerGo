package watch

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
)

func TestGameChangeDuringQueryIsRechecked(t *testing.T) {
	t.Parallel()

	for name, startQuery := range map[string]func(*testing.T, *Tracker, *liveChannel){
		"批量同步": func(t *testing.T, tracker *Tracker, _ *liveChannel) {
			go syncLiveChannel(t, tracker)
		},
		"已有复核在等待时批量同步": func(t *testing.T, tracker *Tracker, live *liveChannel) {
			live.changeGame(t, tracker, "Old")
			go syncLiveChannel(t, tracker)
		},
		"延迟复核": func(t *testing.T, tracker *Tracker, live *liveChannel) {
			live.changeGame(t, tracker, "Old")
			time.Sleep(DefaultOnlineDelay)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tracker, live := newLiveChannelTracker(t)
				startQuery(t, tracker, live)
				synctest.Wait()

				live.changeGame(t, tracker, "New")
				time.Sleep(singleQueryDuration)
				assertTrackedGame(t, tracker, "Old", true)

				time.Sleep(DefaultOnlineDelay + singleQueryDuration)
				assertTrackedGame(t, tracker, "New", false)
			})
		})
	}
}

func TestEventDuringWaitIsRecheckedAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		live.changeGame(t, tracker, "First")
		time.Sleep(DefaultOnlineDelay - 10*time.Second)
		updateSettings(t, tracker)
		lastEventAt := time.Now()

		// 第一次复核不推迟，结果先用上，但第二个事件可能还没有反映出来
		time.Sleep(10*time.Second + singleQueryDuration)
		assertTrackedGame(t, tracker, "First", true)

		live.game.Store("Second")
		time.Sleep(time.Until(lastEventAt.Add(DefaultOnlineDelay + singleQueryDuration)))
		assertTrackedGame(t, tracker, "Second", false)

		time.Sleep(3 * DefaultOnlineDelay)
		if queries := live.singleQueries.Load(); queries != 2 {
			t.Fatalf("应复核两次，实际 %d 次", queries)
		}
	})
}

func TestContinuousEventsAreRecheckedPeriodically(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		for range 30 {
			updateSettings(t, tracker)
			time.Sleep(time.Minute)
		}
		if queries := live.singleQueries.Load(); queries < 8 || queries > 15 {
			t.Fatalf("持续半小时有事件时应每隔两分钟多查一次，实际 %d 次", queries)
		}

		time.Sleep(2 * DefaultOnlineDelay)
		assertTrackedGame(t, tracker, "Old", false)
	})
}

func TestEarlyOfflineResultKeepsPendingOnline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		goOffline(t, tracker)
		time.Sleep(DefaultOnlineDelay)
		live.offline.Store(true)
		goOnline(t, tracker)
		assertPending := func(want bool) {
			t.Helper()
			synctest.Wait()
			if channel, _ := tracker.Channel(1); channel.PendingOnline() != want {
				t.Fatalf("待上线不匹配: got=%t want=%t", channel.PendingOnline(), want)
			}
		}

		syncLiveChannel(t, tracker)
		assertPending(true)

		goOffline(t, tracker)
		assertPending(false)
	})
}

func TestViewersOfOfflineChannelStartRecheck(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		offlineFor time.Duration
		wantAfter  time.Duration
	}{
		"早已离线": {offlineFor: DefaultOnlineDelay},
		"刚下播":  {offlineFor: time.Second, wantAfter: DefaultOnlineDelay - time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tracker, live := newLiveChannelTracker(t)
				goOffline(t, tracker)
				time.Sleep(test.offlineFor)

				live.game.Store("New")
				checkAt := time.Now().Add(test.wantAfter)
				for time.Until(checkAt) > 0 {
					pushViewers(t, tracker)
					time.Sleep(min(30*time.Second, time.Until(checkAt)))
				}
				pushViewers(t, tracker)
				if channel, _ := tracker.Channel(1); !channel.PendingOnline() {
					t.Fatalf("有观众的频道应视为待上线: %+v", channel)
				}
				time.Sleep(singleQueryDuration)
				assertTrackedGame(t, tracker, "New", false)
			})
		})
	}
}

func TestViewersDoNotHurryFailedRecheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		goOffline(t, tracker)
		time.Sleep(DefaultOnlineDelay)
		live.singleFailing.Store(true)

		const attempts, viewersInterval = 4, 30 * time.Second
		for range attempts*(DefaultOnlineDelay+singleStepDuration)/viewersInterval - 1 {
			pushViewers(t, tracker)
			time.Sleep(viewersInterval)
		}
		if queries := live.singleQueries.Load(); queries != attempts {
			t.Fatalf("查询失败后应隔 %s 重试，期望 %d 次，实际 %d 次", DefaultOnlineDelay, attempts, queries)
		}
	})
}

func TestSettingsChangeDoesNotMeanStreamStart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		goOffline(t, tracker)
		live.offline.Store(true)
		updateSettings(t, tracker)
		if channel, _ := tracker.Channel(1); channel.PendingStream {
			t.Fatalf("改设置不代表要开播: %+v", channel)
		}

		goOnline(t, tracker)
		updateSettings(t, tracker)
		if channel, _ := tracker.Channel(1); !channel.PendingOnline() {
			t.Fatalf("开播事件之后应是待上线: %+v", channel)
		}
		time.Sleep(DefaultOnlineDelay + singleQueryDuration)
		assertTrackedGame(t, tracker, "", false)
		if channel, _ := tracker.Channel(1); channel.PendingStream {
			t.Fatalf("复核确认离线后不再是待上线: %+v", channel)
		}
	})
}

func TestOfflineChannelWaitsForNextEvent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		live.changeGame(t, tracker, "Old")
		go syncLiveChannel(t, tracker)
		synctest.Wait()
		goOffline(t, tracker)
		time.Sleep(singleQueryDuration)
		synctest.Wait()
		assertTrackedGame(t, tracker, "", false)

		live.changeGame(t, tracker, "New")
		time.Sleep(DefaultOnlineDelay + singleQueryDuration)
		assertTrackedGame(t, tracker, "New", false)
	})
}

func TestFailedRecheckIsRetriedUntilSuccess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		var logs bytes.Buffer
		tracker.logger = slog.New(slog.NewTextHandler(&logs, nil))
		live.singleFailing.Store(true)
		live.changeGame(t, tracker, "New")

		time.Sleep(3 * (DefaultOnlineDelay + singleQueryDuration))
		assertTrackedGame(t, tracker, "Old", true)
		if queries := live.singleQueries.Load(); queries != 3 {
			t.Fatalf("每次失败后应按同样的延迟再查，期望查询 3 次，实际 %d 次", queries)
		}
		if warnings := strings.Count(logs.String(), "level=WARN"); warnings != 1 {
			t.Fatalf("连续失败应只告警一次，实际 %d 次: %s", warnings, logs.String())
		}

		live.singleFailing.Store(false)
		time.Sleep(DefaultOnlineDelay + singleQueryDuration)
		assertTrackedGame(t, tracker, "New", false)

		time.Sleep(3 * DefaultOnlineDelay)
		if queries := live.singleQueries.Load(); queries != 4 {
			t.Fatalf("成功后不应再查询，期望共 4 次，实际 %d 次", queries)
		}
	})
}

func TestFailedRecheckIsNotRetriedOnceObsolete(t *testing.T) {
	t.Parallel()

	for name, supersede := range map[string]func(*testing.T, *Tracker){
		"频道移除": func(_ *testing.T, tracker *Tracker) { tracker.RemoveChannel(1) },
		"频道移除后重新加入": func(_ *testing.T, tracker *Tracker) {
			tracker.RemoveChannel(1)
			addChannel(tracker, domain.Channel{ID: 1, Login: "live"})
		},
		"频道下播":    goOffline,
		"别的查询已更新": syncLiveChannel,
		"跟踪器关闭": func(t *testing.T, tracker *Tracker) {
			if err := tracker.Close(t.Context()); err != nil {
				t.Fatalf("Close 返回错误: %v", err)
			}
		},
	} {
		for _, stage := range []struct {
			name     string
			elapsed  time.Duration
			failures int
		}{
			{"查询在途", DefaultOnlineDelay, 0},
			{"等待重试中", DefaultOnlineDelay + singleQueryDuration, 1},
		} {
			t.Run(name+"/"+stage.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					tracker, live := newLiveChannelTracker(t)
					var logs bytes.Buffer
					tracker.logger = slog.New(slog.NewTextHandler(&logs, nil))
					live.singleFailing.Store(true)
					live.changeGame(t, tracker, "New")
					time.Sleep(stage.elapsed)
					synctest.Wait()

					supersede(t, tracker)
					time.Sleep(3 * DefaultOnlineDelay)
					synctest.Wait()
					if queries := live.singleQueries.Load(); queries != 1 {
						t.Fatalf("不应再重试，实际共查询 %d 次", queries)
					}
					if failures := strings.Count(logs.String(), "watch.online_check_failed"); failures != stage.failures {
						t.Fatalf("不再需要的复核不应报告失败，实际日志: %s", logs.String())
					}
				})
			})
		}
	}
}
