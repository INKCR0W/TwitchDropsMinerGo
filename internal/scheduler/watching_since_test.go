package scheduler

import (
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func assertWatchingSince(t *testing.T, scheduler *Scheduler, want time.Time) {
	t.Helper()
	if since := scheduler.StatusSnapshot().WatchingSince; !since.Equal(want) {
		t.Fatalf("观看的起点应为 %s，实际 %s", want, since)
	}
}

func TestWatchingSinceSurvivesFailuresAndSwitches(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]int{"拒绝播放": http.StatusForbidden, "服务器错误": http.StatusServiceUnavailable} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				backend.usherStatus = func(int64, time.Duration) int { return status }
				scheduler := backend.start(t)
				assertWatchingSince(t, scheduler, time.Time{})

				advanceClock(directoryQueryDuration + batchQueryDuration)
				since := scheduler.StatusSnapshot().WatchingSince
				if since.IsZero() || since.Before(backend.startedAt) {
					t.Fatalf("开始观看后应有起点: %s", since)
				}
				advanceClock(3 * time.Hour)
				if refused := status == http.StatusForbidden; refused && backend.switches() < 3 {
					t.Fatalf("前置条件: 应反复换台，实际开始观看 %d 次", backend.switches())
				}
				assertWatchingSince(t, scheduler, since)
			})
		})
	}
}

// 下播时调度正在拉取频道，要等拉取完才换台
func TestWatchingSinceSurvivesPauseBeforeSwitch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		scheduler := backend.start(t)
		advanceClock(DefaultMaintenanceReload - time.Minute)
		assertWatching(t, scheduler, 1)
		since := scheduler.StatusSnapshot().WatchingSince

		backend.directoryDelay = 25 * time.Second
		scheduler.Reload()
		advanceClock(time.Second)
		backend.update(1, func(channel *liveChannel) { channel.offline = true })
		backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-down"}`)
		advanceClock(DefaultWatchInterval)
		assertWatching(t, scheduler, 0)
		assertWatchingSince(t, scheduler, since)

		advanceClock(DefaultWatchInterval)
		assertWatching(t, scheduler, 2)
		assertWatchingSince(t, scheduler, since)
	})
}

func TestWatchingSinceRestartsAfterIdle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		scheduler := backend.start(t)
		advanceClock(5 * time.Minute)
		setOffline := func(offline bool, event string) {
			for _, channelID := range []int64{1, 2} {
				backend.update(channelID, func(channel *liveChannel) { channel.offline = offline })
				backend.pubsub.push(t, "video-playback-by-id."+strconv.FormatInt(channelID, 10), event)
			}
		}

		setOffline(true, `{"type":"stream-down"}`)
		advanceClock(time.Minute)
		assertWatching(t, scheduler, 0)
		assertWatchingSince(t, scheduler, time.Time{})

		resumedAt := time.Now()
		setOffline(false, `{"type":"stream-up"}`)
		advanceClock(3 * time.Minute)
		if status := scheduler.StatusSnapshot(); status.WatchingChannelID == 0 || status.WatchingSince.Before(resumedAt) {
			t.Fatalf("空闲后应重新开始观看并重新计时: watching=%d since=%s", status.WatchingChannelID, status.WatchingSince)
		}
	})
}
