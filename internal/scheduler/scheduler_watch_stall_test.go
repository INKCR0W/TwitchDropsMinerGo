package scheduler

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/config"
)

const (
	testStallTimeout = 10 * time.Minute
	// 到时限后还要等一次进度查询，查询之间隔一分钟
	stallDecidedBy = testStallTimeout + 90*time.Second
)

// newStallBackend 有两个 Rust 频道，优先看频道 1
func newStallBackend() *stallBackend {
	backend := &stallBackend{settings: config.Settings{WatchStallMinutes: int(testStallTimeout.Minutes())}}
	backend.campaigns = campaignsFor(rust)
	backend.channels = map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: rust, viewers: 500}}
	return backend
}

// onlyChannel 让频道 1 在 during 期间返回指定状态码
func onlyChannel(status int, during outage) statusFunc {
	return func(channelID int64, elapsed time.Duration) int {
		if channelID == 1 && during.activeAt(elapsed) {
			return status
		}
		return http.StatusOK
	}
}

func (b *stallBackend) assertSwitches(t *testing.T, want int) {
	t.Helper()
	if switches := b.switches(); switches != want {
		t.Fatalf("应开始观看 %d 次，实际 %d 次\n%s", want, switches, b.logs)
	}
}

func TestChannelWithoutProgressIsReplacedAtTimeout(t *testing.T) {
	t.Parallel()
	uncounted := func(b *stallBackend) { b.uncounted = map[int64]outage{1: always} }
	for name, test := range map[string]struct {
		setup func(*stallBackend)
		extra time.Duration // 比平时晚多久判定
	}{
		"播放接口一直拒绝":   {setup: func(b *stallBackend) { b.usherStatus = onlyChannel(http.StatusForbidden, always) }},
		"视频分片一直 404": {setup: func(b *stallBackend) { b.chunkStatus = onlyChannel(http.StatusNotFound, always) }},
		"能播放但不计进度":   {setup: uncounted},
		"查询返回用不上的掉宝": {setup: func(b *stallBackend) { uncounted(b); b.idleSession = unusableDrop }},
		"查询返回的分钟没动":  {setup: func(b *stallBackend) { uncounted(b); b.idleSession = sameMinutes }},
		"不计进度且隔几分钟断一次网，不清零": {setup: func(b *stallBackend) {
			uncounted(b)
			b.playbackFault = func(_ int64, elapsed time.Duration) (int, error) {
				if elapsed%(4*time.Minute) < DefaultWatchInterval {
					return 0, errNetwork
				}
				return http.StatusOK, nil
			}
		}, extra: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				test.setup(backend)
				scheduler := backend.start(t)

				advanceClock(testStallTimeout - 30*time.Second)
				assertWatching(t, scheduler, 1)
				replacedBy := stallDecidedBy + test.extra
				advanceClock(replacedBy - backend.elapsed())
				assertWatching(t, scheduler, 2)

				// 换到的频道有进度，之后刷新也不会换回去
				advanceClock(2 * time.Hour)
				assertWatching(t, scheduler, 2)
				backend.assertSwitches(t, 2)
				if gap := backend.maxHeartbeatGap(2, replacedBy, 15*time.Minute); gap > time.Minute {
					t.Fatalf("换台后心跳中断了 %s", gap)
				}
			})
		})
	}
}

func TestFailuresOutsideChannelKeepWatching(t *testing.T) {
	t.Parallel()
	down := outage{from: 6 * time.Minute, to: 41*time.Minute + 30*time.Second}
	faultWith := func(status int, err error) func(int64, time.Duration) (int, error) {
		return func(_ int64, elapsed time.Duration) (int, error) {
			if down.activeAt(elapsed) {
				return status, err
			}
			return http.StatusOK, nil
		}
	}
	for name, setup := range map[string]func(*stallBackend){
		"断网":     func(b *stallBackend) { b.disconnected = down },
		"播放请求出错": func(b *stallBackend) { b.playbackFault = faultWith(0, errNetwork) },
		"限流":     func(b *stallBackend) { b.playbackFault = faultWith(http.StatusTooManyRequests, nil) },
		"服务器错误":  func(b *stallBackend) { b.playbackFault = faultWith(http.StatusServiceUnavailable, nil) },
		"取不到播放凭据": func(b *stallBackend) {
			b.tokenOutage = down
			// 播放地址失效一次才会重新取凭据
			b.playbackFault = func(_ int64, elapsed time.Duration) (int, error) {
				if down.from <= elapsed && elapsed < down.from+DefaultWatchInterval {
					return 0, errNetwork
				}
				return http.StatusOK, nil
			}
		},
		"进度查询失败": func(b *stallBackend) { b.sessionOutage = down },
		"偶尔拒绝播放": func(b *stallBackend) {
			b.usherStatus = onlyChannel(http.StatusForbidden, outage{to: 3 * time.Minute})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				setup(backend)
				scheduler := backend.start(t)

				advanceClock(65 * time.Minute)
				assertWatching(t, scheduler, 1)
				backend.assertSwitches(t, 1)
				if gap := backend.maxHeartbeatGap(1, down.to+time.Minute, backend.elapsed()); gap > 2*DefaultWatchInterval {
					t.Fatalf("恢复后心跳中断了 %s", gap)
				}
			})
		})
	}
}

func TestClockJumpDoesNotCountAsNoProgress(t *testing.T) {
	t.Parallel()
	for _, pushes := range []bool{true, false} {
		for offset := time.Duration(0); offset < time.Minute; offset += 7 * time.Second {
			t.Run(fmt.Sprintf("推送%t错开%s", pushes, offset), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					backend := newStallBackend()
					backend.pushes = pushes
					backend.clockJump = clockJump{at: 12*time.Minute + offset, by: 40 * time.Minute}
					// 跳变前后恰好有几分钟没有进度，时钟跳过的时间不能补足时限
					backend.uncounted = map[int64]outage{1: {from: 10 * time.Minute, to: 16 * time.Minute}}
					scheduler := backend.start(t)

					advanceClock(30 * time.Minute)
					assertWatching(t, scheduler, 1)
					backend.assertSwitches(t, 1)
				})
			})
		}
	}
}

func TestNewChannelStartsWithFullTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.uncounted = map[int64]outage{1: always, 2: {to: 14 * time.Minute}}
		scheduler := backend.start(t)

		advanceClock(8 * time.Minute)
		backend.update(1, func(channel *liveChannel) { channel.offline = true })
		backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-down"}`)
		advanceClock(20 * time.Minute)
		assertWatching(t, scheduler, 2)
		if strings.Contains(backend.logs.String(), channelStalledLog) {
			t.Fatalf("前一个频道没有进展的时间不应算给新频道\n%s", backend.logs)
		}
	})
}

// 心跳请求很慢，期间换了台，这一轮不算给新频道
func TestSlowHeartbeatDoesNotCountForNewChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const slowRequest = 18 * time.Second
		backend := newStallBackend()
		backend.pushes = true
		backend.uncounted = map[int64]outage{2: always}
		var slow atomic.Bool
		backend.playbackFault = func(channelID int64, _ time.Duration) (int, error) {
			if channelID == 1 && slow.CompareAndSwap(true, false) {
				time.Sleep(slowRequest)
			}
			return http.StatusOK, nil
		}
		scheduler := backend.start(t)
		advanceClock(time.Minute)
		slow.Store(true)
		for slow.Load() {
			advanceClock(time.Second)
		}
		scheduler.SelectChannel(2)
		advanceClock(slowRequest)
		assertWatching(t, scheduler, 2)
		advanceClock(DefaultProgressDelay)
		backend.mu.Lock()
		startedAt := backend.heartbeats[2][0]
		backend.mu.Unlock()

		// 第 30 次心跳后 15 秒结算满时限
		decidedAt := startedAt + testStallTimeout - DefaultWatchInterval + DefaultProgressDelay
		advanceClock(decidedAt - 5*time.Second - backend.elapsed())
		assertWatching(t, scheduler, 2)
		advanceClock(time.Minute)
		assertWatching(t, scheduler, 1)
	})
}

func TestZeroStallMinutesNeverReplacesChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.settings.WatchStallMinutes = 0
		backend.uncounted = map[int64]outage{1: always}
		scheduler := backend.start(t)

		advanceClock(time.Hour)
		assertWatching(t, scheduler, 1)
		backend.assertSwitches(t, 1)
	})
}

// 库存带回分钟增长之后，进度查询有一段时间还是同一个数
func TestMinutesFromRefreshCountAsProgress(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.idleSession = sameMinutes
		backend.sessionOutage = outage{from: 6 * time.Minute, to: 20*time.Minute + 10*time.Second}
		backend.uncounted = map[int64]outage{1: {from: 19 * time.Minute, to: 24 * time.Minute}}
		scheduler := backend.start(t)

		advanceClock(40 * time.Minute)
		assertWatching(t, scheduler, 1)
		backend.assertSwitches(t, 1)
	})
}

// 看满后没有收到推送，查询又不返回会话，判停滞时的刷新会认领，之后的掉宝接着在原频道挂
func TestFullDropsWithoutPushAreClaimedOnStall(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, 3} {
		t.Run(fmt.Sprintf("频道%d", count), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				backend.chain = dropChain{count: 4, minutes: 30}
				backend.channels = rustChannels(count)
				scheduler := backend.start(t)

				advanceClock(time.Minute)
				for claimed := range backend.chain.count {
					limit := time.Duration(claimed+1) * (30*time.Minute + stallDecidedBy + time.Minute)
					for backend.claimedDrops("campaign-rust") == claimed {
						assertWatching(t, scheduler, 1)
						advanceClock(30 * time.Second)
						if backend.elapsed() > limit {
							t.Fatalf("第 %d 个掉宝 %s 内没有领到\n%s", claimed+1, limit, backend.logs)
						}
					}
				}
			})
		})
	}
}

func rustChannels(count int) map[int64]liveChannel {
	channels := make(map[int64]liveChannel)
	for id := int64(1); id <= int64(count); id++ {
		channels[id] = liveChannel{game: rust, viewers: int(900 - id)}
	}
	return channels
}
