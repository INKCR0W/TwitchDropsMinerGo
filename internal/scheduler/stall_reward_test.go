package scheduler

import (
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
)

const rewardTestCampaignID = "reward:rust"

func withReward(spec domain.CampaignSpec) domain.CampaignSpec {
	spec.IsRewardCampaign = true
	return spec
}

// rewardFor 是要看 minutes 分钟的奖励活动
func rewardFor(startedAt time.Time, game domain.Game, minutes int) domain.CampaignSpec {
	return withReward(campaignSpecWithDrop(rewardTestCampaignID, game, startedAt.Add(-time.Hour), startedAt.Add(72*time.Hour), nil, domain.TimedDropSpec{RequiredMinutes: minutes}))
}

func rewardBesideCampaign(startedAt time.Time) []domain.CampaignSpec {
	return append(campaignsFor(rust)(startedAt), rewardFor(startedAt, rust, 90))
}

func rewardMinutes(s *Scheduler) int {
	return s.snapshotCopy().Drops[rewardTestCampaignID+"-drop"].CurrentMinutes()
}

// 普通活动有没有进度，都不打断奖励活动计时
func TestRewardMinutesDoNotDependOnDropProgress(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(*stallBackend){
		"普通掉宝正常推送":  func(b *stallBackend) { b.pushes = true },
		"普通掉宝靠查询":   func(*stallBackend) {},
		"普通掉宝一直不计时": func(b *stallBackend) { b.uncounted = map[int64]outage{1: always} },
		"进度查询一直失败":  func(b *stallBackend) { b.sessionOutage = always },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				backend.campaigns = rewardBesideCampaign
				setup(backend)
				scheduler := backend.start(t)

				advanceClock(45 * time.Minute)
				assertWatching(t, scheduler, 1)
				backend.assertSwitches(t, 1)
				if minutes := rewardMinutes(scheduler); minutes < 42 || minutes > 45 {
					t.Fatalf("观看 45 分钟，奖励活动只应略少于 45 分钟，实际 %d", minutes)
				}
			})
		})
	}
}

// 普通活动剩余分钟少，先轮到；停滞后同频道改挂奖励活动，普通活动恢复后接着挂
func TestRewardTakesOverStalledCampaignOnSameChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const recoversAt = 40 * time.Minute
		backend := newStallBackend()
		backend.campaigns = rewardBesideCampaign
		backend.chain.minutes = 60
		backend.frozen = map[string]outage{"campaign-rust": {to: recoversAt}}
		backend.channels = rustChannels(1)
		// 判停滞前已能播放，不算拒绝播放造成的
		backend.usherStatus = onlyChannel(http.StatusForbidden, outage{to: 3 * time.Minute})
		scheduler := backend.start(t)

		advanceClock(testStallTimeout - time.Minute)
		if minutes := rewardMinutes(scheduler); minutes != 0 {
			t.Fatalf("挂普通活动的时间不应算给奖励活动，实际 %d 分钟", minutes)
		}
		advanceClock(recoversAt - backend.elapsed())
		atRecovery := rewardMinutes(scheduler)
		if atRecovery < 26 || atRecovery > 30 {
			t.Fatalf("停滞后的半小时应都算给奖励活动，实际 %d 分钟\n%s", atRecovery, backend.logs)
		}
		advanceClock(30 * time.Minute)
		if minutes := rewardMinutes(scheduler); minutes > atRecovery+3 {
			t.Fatalf("普通活动恢复后应马上改回，奖励活动又计了 %d 分钟", minutes-atRecovery)
		}
		advanceClock(3 * time.Hour)
		if claimed, minutes := backend.claimedDrops("campaign-rust"), rewardMinutes(scheduler); claimed != 1 || minutes != 90 {
			t.Fatalf("两个活动都应挂满: 普通活动领取 %d 个，奖励活动 %d 分钟\n%s", claimed, minutes, backend.logs)
		}
	})
}

// 普通活动停滞时，优先游戏的奖励活动仍排在其他游戏前面
func TestStalledCampaignDoesNotGiveUpPreferredReward(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newPriorityBackend(1)
		backend.chain.minutes = 30
		backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
			return append(campaignsFor(apex, rust)(startedAt), rewardFor(startedAt, apex, 60))
		}
		scheduler := backend.start(t)

		advanceClock(35 * time.Minute)
		assertWatching(t, scheduler, 1)
		advanceClock(40 * time.Minute)
		if minutes := rewardMinutes(scheduler); minutes != 60 {
			t.Fatalf("奖励活动应已挂满，实际 %d 分钟\n%s", minutes, backend.logs)
		}
	})
}

// 都能挂奖励活动时，先看普通活动也有进度的频道
func TestChannelWithWorkingCampaignIsPreferredForReward(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.chain.minutes = 60
		backend.campaigns = rewardBesideCampaign
		backend.uncounted = map[int64]outage{1: always}
		scheduler := backend.start(t)

		advanceClock(stallDecidedBy)
		assertWatching(t, scheduler, 2)
	})
}

// 挂其他活动之前剩下的零头不能接着算给奖励活动
func TestRewardMinuteStartsOverAfterOtherCampaign(t *testing.T) {
	t.Parallel()
	now := testTime()
	normal := mustCampaign(t, campaignSpec(now, "campaign-normal", rust, now.Add(-time.Hour), now.Add(time.Hour), nil))
	reward := mustCampaign(t, rewardFor(now, rust, 50))
	scheduler := newTestScheduler(t, testSchedulerOptions{})
	scheduler.wantedGames = []domain.Game{rust}
	channel := progressLogChannel(1, rust)
	trackChannels(scheduler, channel)
	scheduler.watch(channel.ID)

	for _, step := range []struct {
		campaigns []*domain.DropsCampaign
		elapsed   time.Duration
		minutes   int
	}{
		{[]*domain.DropsCampaign{reward}, 40 * time.Second, 0},
		{[]*domain.DropsCampaign{reward, normal}, 40 * time.Second, 0},
		{[]*domain.DropsCampaign{reward}, 40 * time.Second, 0},
		{[]*domain.DropsCampaign{reward}, 20 * time.Second, 1},
	} {
		scheduler.snapshot = snapshotFromCampaigns(step.campaigns...)
		settleRounds(t, scheduler, channel, step.elapsed)
		if minutes := rewardMinutes(scheduler); minutes != step.minutes {
			t.Fatalf("奖励活动应为 %d 分钟，实际 %d 分钟", step.minutes, minutes)
		}
	}
}

func TestRewardFinishesWhileCampaignOfSameGameIsStuck(t *testing.T) {
	t.Parallel()
	for _, session := range []idleSession{noSession, unusableDrop, sameMinutes} {
		for _, count := range []int{1, 2, 5} {
			t.Run(fmt.Sprintf("应答%d频道%d", session, count), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					backend := newStallBackend()
					backend.campaigns = rewardBesideCampaign
					backend.chain.minutes = 60
					backend.idleSession = session
					backend.frozen = map[string]outage{"campaign-rust": always}
					backend.channels = rustChannels(count)
					scheduler := backend.start(t)

					// 每个频道先花一个时限试普通活动，换台时丢掉不足一分钟的零头
					advanceClock(90*time.Minute + time.Duration(count)*(stallDecidedBy+time.Minute))
					if minutes := rewardMinutes(scheduler); minutes != 90 {
						t.Fatalf("普通活动停滞后应轮到奖励活动，实际 %d/90 分钟\n%s", minutes, backend.logs)
					}
				})
			})
		}
	}
}

// 拒绝播放时奖励活动也计不了时，要让给其他频道，再让给其他游戏
func TestRefusedChannelsYieldRewardCampaign(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		refused       int64
		sessionOutage outage
	}{
		"还有能播放的频道":        {refused: 1},
		"全都拒绝播放":          {refused: 2},
		"还有能播放的频道，查询一直失败": {refused: 1, sessionOutage: always},
		"全都拒绝播放，查询一直失败":   {refused: 2, sessionOutage: always},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newPriorityBackend(2)
				backend.sessionOutage = test.sessionOutage
				backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
					return append(campaignsFor(rust)(startedAt), rewardFor(startedAt, apex, 60))
				}
				backend.usherStatus = func(channelID int64, _ time.Duration) int {
					if channelID <= test.refused {
						return http.StatusForbidden
					}
					return http.StatusOK
				}
				scheduler := backend.start(t)

				advanceClock(time.Duration(test.refused) * stallDecidedBy)
				if test.refused == 2 {
					assertWatching(t, scheduler, 100)
					return
				}
				assertWatching(t, scheduler, 2)
				advanceClock(65 * time.Minute)
				if minutes := rewardMinutes(scheduler); minutes != 60 {
					t.Fatalf("应在能播放的频道上挂满奖励活动，实际 %d 分钟\n%s", minutes, backend.logs)
				}
				assertWatching(t, scheduler, 100)
			})
		})
	}
}

// 限定活动、普通活动、奖励活动各有能推进的频道，混着没开掉宝和不计进度的频道，都应挂满
func TestEveryCampaignFinishesOnMixedChannels(t *testing.T) {
	t.Parallel()
	const restrictedOnly, open, dropsDisabled = 1, 2, 3
	for name, broken := range map[string][]int64{
		"频道都正常":    nil,
		"各有一个坏频道":  {11, 12, 13},
		"坏频道观众都更多": {11, 12, 13, 21, 22, 23},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				backend.chain.minutes = 60
				backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
					return append(rewardBesideCampaign(startedAt), restrictedCampaign(startedAt, 72*time.Hour, restrictedOnly, 11, 21))
				}
				backend.channels = map[int64]liveChannel{
					restrictedOnly: {game: rust, viewers: 300, dropsDisabled: true},
					open:           {game: rust, viewers: 200},
					dropsDisabled:  {game: rust, viewers: 400, dropsDisabled: true},
				}
				backend.uncounted = make(map[int64]outage)
				for _, id := range broken {
					// 个位数与正常频道对应
					channel := backend.channels[id%10]
					channel.viewers += 1000
					backend.channels[id] = channel
					backend.uncounted[id] = always
				}
				scheduler := backend.start(t)

				advanceClock(3*60*time.Minute + 30*time.Minute + time.Duration(len(broken)+3)*2*stallDecidedBy)
				restricted, normal := backend.claimedDrops("campaign-restricted"), backend.claimedDrops("campaign-rust")
				if minutes := rewardMinutes(scheduler); restricted != 1 || normal != 1 || minutes != 90 {
					t.Fatalf("应都挂满: 限定活动领取 %d 个，普通活动领取 %d 个，奖励活动 %d 分钟\n%s", restricted, normal, minutes, backend.logs)
				}
			})
		})
	}
}

// 特殊活动不看频道在播什么游戏，下播后也不能再选它
func TestOfflineChannelIsNotWatchedForSpecialReward(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		special := domain.Game{ID: domain.SpecialEventsGameID, Name: "Special Events"}
		backend := newStallBackend()
		backend.channels = map[int64]liveChannel{1: {game: special, viewers: 9}}
		backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
			return []domain.CampaignSpec{withReward(campaignsFor(special)(startedAt)[0])}
		}
		scheduler := backend.start(t)
		advanceClock(30 * time.Second)
		assertWatching(t, scheduler, 1)

		backend.update(1, func(channel *liveChannel) { channel.offline = true })
		for range 60 {
			advanceClock(30 * time.Second)
			if backend.elapsed() > 2*time.Minute {
				assertWatching(t, scheduler, 0)
			}
		}
	})
}
