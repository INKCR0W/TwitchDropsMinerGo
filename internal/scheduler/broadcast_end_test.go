package scheduler

import (
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestEndedBroadcastIsLeftAtOnce(t *testing.T) {
	t.Parallel()
	for name, stallMinutes := range map[string]int{"开启停滞判断": 10, "关闭停滞判断": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				backend.settings.WatchStallMinutes = stallMinutes
				scheduler := backend.start(t)
				advanceClock(5 * time.Minute)
				assertWatching(t, scheduler, 1)

				backend.update(1, func(channel *liveChannel) { channel.offline = true })
				advanceClock(time.Minute)
				assertWatching(t, scheduler, 2)
				if channel := trackedChannel(scheduler, 1); channel.Online() {
					t.Fatalf("播放接口说直播已结束的频道应置离线: %+v", channel)
				}

				// 不回避，重新开播就能再看
				backend.update(1, func(channel *liveChannel) { channel.offline = false })
				backend.update(2, func(channel *liveChannel) { channel.offline = true })
				backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-up"}`)
				advanceClock(3 * time.Minute)
				assertWatching(t, scheduler, 1)
			})
		})
	}
}

// Twitch 一直说同一场在播，播放接口一直返回 404
func TestChannelReportedLiveButNotFoundDoesNotCauseRepeatedSwitches(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(1)
		backend.usherStatus = onlyChannel(http.StatusNotFound, always)
		scheduler := backend.start(t)

		for range 4 * 60 {
			advanceClock(30 * time.Second)
			if slices.Contains(backend.pubsub.subscribedKeys(), "video-playback-by-id.1") {
				backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"viewcount","viewers":900}`)
			}
			if backend.elapsed() > time.Minute && scheduler.WatchingChannelID() == 0 {
				t.Fatalf("不应停看\n%s", backend.logs)
			}
		}
		// 首次 404 换走一次，之后每次试满时限才换走，两小时内会试 2 到 3 次
		if switches := backend.switches(); switches > 8 {
			t.Fatalf("不应反复换台，实际开始观看 %d 次\n%s", switches, backend.logs)
		}
		if minutes := backend.minutes("campaign-rust"); minutes < 80 {
			t.Fatalf("应主要在看能播放的频道，两小时只挂了 %d 分钟\n%s", minutes, backend.logs)
		}
	})
}
