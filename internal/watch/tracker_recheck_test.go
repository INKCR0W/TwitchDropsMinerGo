package watch

import (
	"bytes"
	"context"
	"errors"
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

func TestQueryStartedAfterEventReplacesRecheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		live.changeGame(t, tracker, "Old")
		live.changeGame(t, tracker, "New")

		syncLiveChannel(t, tracker)
		assertTrackedGame(t, tracker, "New", false)

		time.Sleep(3 * DefaultOnlineDelay)
		if queries := live.singleQueries.Load(); queries != 0 {
			t.Fatalf("已同步过的频道不应再复核，实际查询 %d 次", queries)
		}
	})
}

func TestSlowQueryDoesNotOverwriteNewerResult(t *testing.T) {
	t.Parallel()

	for name, eventAfterResult := range map[string]bool{"之后没有事件": false, "之后又有事件": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tracker, live := newLiveChannelTracker(t)
				startSlowQuery(t, tracker)
				live.changeGame(t, tracker, "New")
				syncLiveChannel(t, tracker)
				assertTrackedGame(t, tracker, "New", false)
				if eventAfterResult {
					live.changeGame(t, tracker, "New")
				}

				time.Sleep(singleQueryDuration - batchSyncDuration)
				assertTrackedGame(t, tracker, "New", eventAfterResult)

				time.Sleep(DefaultOnlineDelay + singleQueryDuration)
				assertTrackedGame(t, tracker, "New", false)
			})
		})
	}
}

func TestLaterQueryAppliesAfterEarlierOne(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		go syncLiveChannel(t, tracker)
		synctest.Wait()
		live.changeGame(t, tracker, "New")
		startSlowQuery(t, tracker)

		time.Sleep(batchSyncDuration)
		assertTrackedGame(t, tracker, "Old", true)
		time.Sleep(singleQueryDuration - batchSyncDuration)
		assertTrackedGame(t, tracker, "New", false)
	})
}

func TestQueryStartedBeforeAddChannelIsDiscarded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		live.changeGame(t, tracker, "Old")
		time.Sleep(DefaultOnlineDelay)
		synctest.Wait()

		live.game.Store("New")
		tracker.AddChannel(domain.Channel{ID: 1, Login: "live", Stream: &domain.Stream{BroadcastID: 10, Game: &domain.Game{Name: "New"}}})
		time.Sleep(singleQueryDuration)
		assertTrackedGame(t, tracker, "New", true)

		time.Sleep(DefaultOnlineDelay + singleQueryDuration)
		assertTrackedGame(t, tracker, "New", false)
	})
}

func TestCanceledQueryKeepsCurrentState(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		live.game.Store("New")
		ctx, cancel := context.WithTimeout(t.Context(), singleStepDuration+batchQueryDuration)
		defer cancel()
		if _, err := tracker.SyncChannel(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("查到一半被取消时应返回取消原因，实际为 %v", err)
		}
		assertTrackedGame(t, tracker, "Old", false)
	})
}

func TestOfflineChannelWaitsForNextEvent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		live.changeGame(t, tracker, "Old")
		startSlowQuery(t, tracker)
		goOffline(t, tracker)
		time.Sleep(singleQueryDuration)
		synctest.Wait()
		if channel, _ := tracker.Channel(1); channel.Stream != nil || channel.PendingStream {
			t.Fatalf("下播后不应再等待复核，之前开始的查询也不应生效: %+v", channel)
		}

		live.changeGame(t, tracker, "New")
		time.Sleep(DefaultOnlineDelay + singleQueryDuration)
		assertTrackedGame(t, tracker, "New", false)
	})
}

func TestAddChannelIgnoresPendingStateOfCaller(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		tracker.AddChannel(domain.Channel{ID: 1, Login: "live", PendingStream: true})
		assertTrackedGame(t, tracker, "Old", false)

		live.changeGame(t, tracker, "New")
		tracker.AddChannel(domain.Channel{ID: 1, Login: "live"})
		assertTrackedGame(t, tracker, "Old", true)

		tracker.AddChannel(domain.Channel{ID: 2, Login: "new", PendingStream: true})
		if channel, _ := tracker.Channel(2); channel.PendingStream {
			t.Fatal("没有安排复核的频道不应处于待上线状态")
		}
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
			tracker.AddChannel(domain.Channel{ID: 1, Login: "live"})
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
					if failures := strings.Count(logs.String(), "将继续重试"); failures != stage.failures {
						t.Fatalf("不再需要的复核不应报告失败，实际日志: %s", logs.String())
					}
				})
			})
		}
	}
}
