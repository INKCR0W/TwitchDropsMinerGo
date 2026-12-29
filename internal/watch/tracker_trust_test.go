package watch

import (
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
)

func TestQueriesSoonAfterEvents(t *testing.T) {
	t.Parallel()

	queries := map[string]func(*testing.T, *Tracker, *liveChannel){
		"批量": func(t *testing.T, tracker *Tracker, _ *liveChannel) { syncLiveChannel(t, tracker) },
		"目录": func(_ *testing.T, tracker *Tracker, live *liveChannel) {
			listLiveChannel(tracker, live.game.Load().(string), time.Now())
		},
	}
	for name, test := range map[string]struct {
		event      func(*testing.T, *Tracker)
		wantGame   string
		rechecking bool
	}{
		"下播后不采信":        {event: goOffline},
		"开播后采信但继续复核":    {event: goOnline, wantGame: "Early", rechecking: true},
		"设置变化后采信但继续复核":  {event: updateSettings, wantGame: "Early", rechecking: true},
		"下播又开播后仍按下播不采信": {event: func(t *testing.T, tracker *Tracker) { goOffline(t, tracker); goOnline(t, tracker) }, rechecking: true},
	} {
		for queryName, query := range queries {
			t.Run(name+"/"+queryName, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					tracker, live := newLiveChannelTracker(t)
					// 复核自己一直查不到，状态只会由 query 改变
					live.singleFailing.Store(true)
					test.event(t, tracker)
					settledAt := time.Now().Add(DefaultOnlineDelay)

					live.game.Store("Early")
					time.Sleep(DefaultOnlineDelay - time.Second)
					query(t, tracker, live)
					assertTrackedGame(t, tracker, test.wantGame, test.rechecking)

					live.game.Store("New")
					time.Sleep(time.Until(settledAt))
					query(t, tracker, live)
					assertTrackedGame(t, tracker, "New", false)
				})
			})
		}
	}
}

func TestRemovedChannelKeepsWaitingForTrust(t *testing.T) {
	t.Parallel()

	for name, readd := range map[string]func(*testing.T, *Tracker){
		"目录": func(_ *testing.T, tracker *Tracker) { listLiveChannel(tracker, "New", time.Now()) },
		"限定名单": func(t *testing.T, tracker *Tracker) {
			tracker.SetACLChannels([]domain.Channel{{ID: 1, Login: "live"}})
			syncLiveChannel(t, tracker)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tracker, live := newLiveChannelTracker(t)
				live.game.Store("New")
				goOffline(t, tracker)
				trustedAt := time.Now().Add(DefaultOnlineDelay)

				// 连续移除两次也不能忘
				for range 2 {
					tracker.RemoveChannel(1)
					time.Sleep(time.Second)
					readd(t, tracker)
					assertTrackedGame(t, tracker, "", false)
				}

				tracker.RemoveChannel(1)
				time.Sleep(time.Until(trustedAt))
				readd(t, tracker)
				assertTrackedGame(t, tracker, "New", false)

				tracker.RemoveChannel(1)
				if len(tracker.removed) != 0 {
					t.Fatalf("已经到时的记录应清掉: %v", tracker.removed)
				}
			})
		})
	}
}

func TestQueriesApplyInStartOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		live.changeGame(t, tracker, "Old")
		time.Sleep(DefaultOnlineDelay)
		synctest.Wait()
		// 复核在途时又有事件，之后的查询不会让它停下
		updateSettings(t, tracker)
		settledAt := time.Now().Add(DefaultOnlineDelay)
		time.Sleep(time.Second)
		live.game.Store("New")
		listedAt := time.Now()
		time.Sleep(time.Second)
		syncLiveChannel(t, tracker)
		assertTrackedGame(t, tracker, "New", true)

		listLiveChannel(tracker, "Listed", listedAt)
		assertTrackedGame(t, tracker, "New", true)
		time.Sleep(singleQueryDuration)
		assertTrackedGame(t, tracker, "New", true)

		time.Sleep(time.Until(settledAt) - time.Second)
		go syncLiveChannel(t, tracker)
		synctest.Wait()
		live.game.Store("Newer")
		time.Sleep(batchSyncDuration)
		assertTrackedGame(t, tracker, "New", true)
		time.Sleep(singleQueryDuration)
		assertTrackedGame(t, tracker, "Newer", false)
	})
}

func TestCanceledQueryKeepsCurrentState(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		live.changeGame(t, tracker, "New")
		time.Sleep(DefaultOnlineDelay + singleStepDuration + batchQueryDuration)
		if err := tracker.Close(t.Context()); err != nil {
			t.Fatalf("Close 返回错误: %v", err)
		}
		assertTrackedGame(t, tracker, "Old", false)
	})
}

func TestAddChannelIgnoresPendingStateOfCaller(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		addChannel(tracker, domain.Channel{ID: 1, Login: "live", PendingStream: true})
		assertTrackedGame(t, tracker, "Old", false)

		live.changeGame(t, tracker, "New")
		addChannel(tracker, domain.Channel{ID: 1, Login: "live"})
		assertTrackedGame(t, tracker, "Old", true)

		addChannel(tracker, domain.Channel{ID: 2, Login: "new", PendingStream: true})
		if channel, _ := tracker.Channel(2); channel.PendingStream {
			t.Fatal("没有安排复核的频道不应处于待上线状态")
		}
	})
}
