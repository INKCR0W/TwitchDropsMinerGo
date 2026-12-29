package scheduler

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
)

var dota = domain.Game{ID: 3, Name: "Dota"}

// retryRound 是相邻两次再试失败最多隔多久：间隔满后等到下一次刷新，再试满一个时限
const retryRound = stallCooldownTrials*testStallTimeout + DefaultMaintenanceReload + stallDecidedBy

// newTurnsBackend 在 newPriorityBackend 之后再加一个一直正常的游戏，没有频道可再试时就看它的频道 200
func newTurnsBackend(stalled int64) *stallBackend {
	backend := newPriorityBackend(stalled)
	backend.settings.Priority = append(backend.settings.Priority, dota.Name)
	backend.campaigns = campaignsFor(apex, rust, dota)
	backend.pushes, backend.chain.minutes = true, 6000
	backend.channels[200] = liveChannel{game: dota, viewers: 500}
	return backend
}

// assertProgressWithin 断言活动在 limit 内又有进度
func (b *stallBackend) assertProgressWithin(t *testing.T, campaignID string, limit time.Duration) {
	t.Helper()
	before, since := b.minutes(campaignID), b.elapsed()
	for b.minutes(campaignID) == before {
		if b.elapsed()-since > limit {
			t.Fatalf("%s 应在 %s 内又有进度\n%s", campaignID, limit, b.logs)
		}
		advanceClock(30 * time.Second)
	}
}

func waitUntilWatching(t *testing.T, s *Scheduler, b *stallBackend, channelID int64) {
	t.Helper()
	for since := b.elapsed(); s.WatchingChannelID() != channelID; advanceClock(30 * time.Second) {
		if b.elapsed()-since > 24*time.Hour {
			t.Fatalf("一天内没有轮到频道 %d\n%s", channelID, b.logs)
		}
	}
}

// 更优先的频道一直坏着，好频道卡住后仍轮得到再试，等待不随坏频道变多而变长
func TestStuckChannelGetsItsTurnPastPreferredStalledOnes(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		stalled    int64
		stuckFor   time.Duration
		restricted bool // 坏的是好频道同游戏的限定频道，否则属于更优先的游戏
	}{
		"优先游戏坏两个":      {stalled: 2, stuckFor: 12 * time.Minute},
		"限定频道坏两个":      {stalled: 2, stuckFor: 12 * time.Minute, restricted: true},
		"优先游戏坏二十个且卡得久": {stalled: 20, stuckFor: 150 * time.Minute},
		"限定频道坏二十个且卡得久": {stalled: 20, stuckFor: 150 * time.Minute, restricted: true},
	} {
		// 坏频道再试的先后和间隔取决于卡住的时刻，错开几种
		for _, offset := range []time.Duration{0, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 40 * time.Minute} {
			t.Run(fmt.Sprintf("%s错开%s", name, offset), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					const good = 100
					backend := newTurnsBackend(test.stalled)
					if test.restricted {
						var restricted []int64
						for id := int64(1); id <= test.stalled; id++ {
							backend.channels[id] = liveChannel{game: rust, viewers: 900}
							restricted = append(restricted, id)
						}
						backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
							return append(campaignsFor(rust, dota)(startedAt), restrictedCampaign(startedAt, 72*time.Hour, restricted...))
						}
					}
					scheduler := backend.start(t)

					advanceClock(12*time.Hour + offset)
					for scheduler.WatchingChannelID() != good {
						advanceClock(30 * time.Second)
					}
					backend.mu.Lock()
					backend.uncounted[good] = outage{to: backend.elapsed() + test.stuckFor}
					backend.mu.Unlock()
					advanceClock(test.stuckFor)

					// 通常两轮以内。换台前挂的分钟偶尔会算给限定的坏频道，让它和好频道一起排队，多留几轮
					backend.assertProgressWithin(t, "campaign-rust", 6*retryRound)
				})
			})
		}
	}
}

// 优先游戏坏了很久，其间第二优先的频道也坏了，优先游戏恢复后不用等第二优先补足再试次数
func TestLongStalledPreferredGameGetsItsTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const othersStallAt, recoversAt = 12 * time.Hour, 18 * time.Hour
		backend := newTurnsBackend(1)
		backend.uncounted[1] = outage{to: recoversAt}
		for id := int64(100); id < 105; id++ {
			backend.channels[id] = liveChannel{game: rust, viewers: 500}
			backend.uncounted[id] = outage{from: othersStallAt, to: always.to}
		}
		backend.start(t)

		advanceClock(recoversAt)
		backend.assertProgressWithin(t, "campaign-apex", 2*retryRound)
	})
}

// 停滞过的频道再试时一直播放失败，也要在时限内让给正常的频道
func TestRetryThatCannotPlayGivesWay(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]struct {
		status int
		err    error
	}{
		"服务器错误":  {status: http.StatusServiceUnavailable},
		"播放请求出错": {err: errNetwork},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const failsFrom = 2 * time.Hour
				backend := newPriorityBackend(1)
				backend.chain.minutes = 6000
				backend.playbackFault = func(channelID int64, elapsed time.Duration) (int, error) {
					if channelID == 1 && elapsed >= failsFrom {
						return fault.status, fault.err
					}
					return http.StatusOK, nil
				}
				backend.start(t)

				advanceClock(failsFrom)
				for backend.elapsed() < failsFrom+12*time.Hour {
					backend.assertProgressWithin(t, "campaign-rust", stallDecidedBy+2*time.Minute)
				}
			})
		})
	}
}

// 停滞过的频道又有过进展，之后一直播放失败，也要在时限内让给正常的频道
func TestStalledChannelStillGivesWayAfterProgress(t *testing.T) {
	t.Parallel()
	const restrictedBad = 1
	for name, test := range map[string]struct {
		failsFrom time.Duration
		recovery  outage // 限定频道正常计进度的时间
	}{
		"进展是换台前挂的": {failsFrom: 15 * time.Minute},
		"真的恢复过":    {failsFrom: 4 * time.Hour, recovery: outage{from: time.Hour, to: 4 * time.Hour}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newTurnsBackend(0)
				backend.pushes = false // 换台前挂的最后几分钟要到换台后才看得到
				backend.channels[restrictedBad] = liveChannel{game: rust, viewers: 900}
				backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
					return append(campaignsFor(rust, dota)(startedAt), restrictedCampaign(startedAt, 72*time.Hour, restrictedBad))
				}
				backend.uncounted[restrictedBad] = always
				backend.playbackFault = func(channelID int64, elapsed time.Duration) (int, error) {
					if channelID == restrictedBad && elapsed >= test.failsFrom {
						return http.StatusServiceUnavailable, nil
					}
					return http.StatusOK, nil
				}
				scheduler := backend.start(t)

				if test.recovery.to > 0 {
					advanceClock(test.recovery.from)
					backend.mu.Lock()
					backend.uncounted[restrictedBad] = outage{}
					backend.mu.Unlock()
					advanceClock(test.recovery.to - test.recovery.from)
					assertWatching(t, scheduler, restrictedBad)
				}
				advanceClock(test.failsFrom - backend.elapsed())
				for backend.elapsed() < test.failsFrom+24*time.Hour {
					backend.assertProgressWithin(t, "campaign-rust", 2*stallDecidedBy)
				}
			})
		})
	}
}

// 再试中的频道一直播放失败时，更优先的频道恢复后仍轮得到
func TestRecoveredChannelGetsItsTurnPastFailingRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newTurnsBackend(1)
		backend.uncounted[100] = always
		var failing atomic.Bool
		backend.playbackFault = func(channelID int64, _ time.Duration) (int, error) {
			if channelID == 100 && failing.Load() {
				return http.StatusServiceUnavailable, nil
			}
			return http.StatusOK, nil
		}
		scheduler := backend.start(t)

		advanceClock(8 * time.Hour)
		waitUntilWatching(t, scheduler, backend, 1)
		waitUntilWatching(t, scheduler, backend, 100)
		failing.Store(true)
		backend.mu.Lock()
		backend.uncounted[1] = outage{}
		backend.mu.Unlock()
		backend.assertProgressWithin(t, "campaign-apex", 2*retryRound)
	})
}

// 时限改为 0 后不再轮流再试，停滞过的频道也按游戏顺序选
func TestZeroStallMinutesIgnoresPastStalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newTurnsBackend(1)
		backend.uncounted[100] = always
		scheduler := backend.start(t)

		// 频道 1 刚再试失败，按轮流该试频道 100
		advanceClock(8 * time.Hour)
		waitUntilWatching(t, scheduler, backend, 1)
		waitUntilWatching(t, scheduler, backend, 200)
		backend.mu.Lock()
		backend.uncounted[1] = outage{}
		backend.mu.Unlock()
		// 公开入口会把 0 改成默认时限
		scheduler.mu.Lock()
		scheduler.settings.WatchStallMinutes = 0
		scheduler.mu.Unlock()
		scheduler.Reload()

		backend.assertProgressWithin(t, "campaign-apex", 3*time.Minute)
		advanceClock(3 * time.Hour)
		assertWatching(t, scheduler, 1)
	})
}

// 停滞过的频道播放失败时不能给奖励活动计时
func TestFailedPlaybackAfterStallDoesNotCountForReward(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const failsFrom = 30 * time.Minute
		backend := newStallBackend()
		backend.campaigns = rewardBesideCampaign
		backend.chain.minutes = 60 // 比奖励活动先挂，停滞后才轮到奖励活动
		backend.channels = rustChannels(1)
		backend.frozen = map[string]outage{"campaign-rust": always}
		backend.playbackFault = func(_ int64, elapsed time.Duration) (int, error) {
			if elapsed >= failsFrom {
				return http.StatusServiceUnavailable, nil
			}
			return http.StatusOK, nil
		}
		scheduler := backend.start(t)

		advanceClock(failsFrom)
		minutes, progressedAt := rewardMinutes(scheduler), scheduler.StatusSnapshot().LastProgressAt
		if minutes == 0 {
			t.Fatalf("前置条件: 停滞后应在挂奖励活动\n%s", backend.logs)
		}
		advanceClock(time.Hour)
		if got := rewardMinutes(scheduler); got != minutes {
			t.Fatalf("播放失败的时间不应算给奖励活动，多计了 %d 分钟\n%s", got-minutes, backend.logs)
		}
		if got := scheduler.StatusSnapshot().LastProgressAt; !got.Equal(progressedAt) {
			t.Fatalf("播放失败不应算作有进展，最近进展由 %s 变为 %s", progressedAt, got)
		}
	})
}
