package scheduler

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/inventory"
)

func TestEstimatedMinutesLastOnlyWhileQueriesFail(t *testing.T) {
	t.Parallel()
	for name, session := range map[string]idleSession{"没有会话": noSession, "用不上的掉宝": unusableDrop, "分钟没动": sameMinutes} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newStallBackend()
				backend.settings.WatchStallMinutes = 0
				backend.idleSession = session
				backend.uncounted = map[int64]outage{1: always}
				backend.sessionOutage = outage{from: 5 * time.Minute, to: 12 * time.Minute}
				scheduler := backend.start(t)
				assertEstimated := func(from, to int) {
					t.Helper()
					if minutes := scheduler.snapshotCopy().Drops["campaign-rust-drop"].ExtraCurrentMinutes; minutes < from || minutes > to {
						t.Fatalf("补的分钟应在 %d 到 %d 之间，实际 %d", from, to, minutes)
					}
				}

				advanceClock(5*time.Minute - time.Second)
				assertEstimated(0, 0)
				advanceClock(7 * time.Minute)
				assertEstimated(6, 7)
				advanceClock(90 * time.Second)
				assertEstimated(0, 0)
				if at := scheduler.StatusSnapshot().LastProgressAt; !at.IsZero() {
					t.Fatalf("补的分钟不是真实进展: %s", at)
				}
			})
		})
	}
}

func TestRefusedPlaybackIsNotEstimated(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.usherStatus = onlyChannel(http.StatusForbidden, always)
		backend.sessionOutage = always
		scheduler := backend.start(t)

		advanceClock(8 * time.Minute)
		if minutes := scheduler.snapshotCopy().Drops["campaign-rust-drop"].CurrentMinutes(); minutes != 0 {
			t.Fatalf("没有播放成功，不应补分钟，实际补了 %d", minutes)
		}
	})
}

// 推送正常时不查询，查询接口坏了也不补分钟
func TestPushedProgressNeedsNoEstimate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.pushes = true
		backend.sessionOutage = always
		scheduler := backend.start(t)

		for range 18 {
			advanceClock(time.Minute)
			drop := scheduler.snapshotCopy().Drops["campaign-rust-drop"]
			if drop.ExtraCurrentMinutes != 0 || drop.RealCurrentMinutes < backend.minutes("campaign-rust") {
				t.Fatalf("应只用推送的分钟: 真实 %d 补 %d", drop.RealCurrentMinutes, drop.ExtraCurrentMinutes)
			}
		}
		if backend.logs.contains("scheduler.current_drop_query_failed") {
			t.Fatalf("收到推送后不应再查询\n%s", backend.logs)
		}
	})
}

func TestWatchingContinuesWhileProgressIsUnknown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.sessionOutage = outage{from: 30 * time.Minute, to: 210 * time.Minute}
		backend.refreshOutage = backend.sessionOutage
		scheduler := backend.start(t)

		for backend.elapsed() < 4*time.Hour {
			advanceClock(30 * time.Second)
			assertWatching(t, scheduler, 1)
		}
		if minutes := backend.minutes("campaign-rust"); minutes < 235 {
			t.Fatalf("观看 4 小时只挂了 %d 分钟\n%s", minutes, backend.logs)
		}
	})
}

// 本地补满之后，或频道被标为没开掉宝时，Twitch 报告的分钟仍应写入并算进展
func TestReportedMinutesReplaceFullEstimate(t *testing.T) {
	t.Parallel()
	now := testTime()
	snapshotWith := func(minutes, estimated int) inventory.Snapshot {
		return snapshotFromCampaigns(mustCampaign(t, campaignSpecWithDrop("campaign", rust, now.Add(-time.Hour), now.Add(time.Hour), nil,
			domain.TimedDropSpec{RequiredMinutes: 30, RealCurrentMinutes: minutes, ExtraCurrentMinutes: estimated})))
	}
	for name, report := range map[string]func(*Scheduler) error{
		"推送": func(s *Scheduler) error {
			s.processDropProgress(dropEventMessage{Data: dropEventData{DropID: "campaign-drop", CurrentProgressMin: 9}})
			return nil
		},
		"刷新": func(s *Scheduler) error {
			_, err := s.handleInventoryFetch(t.Context())
			return err
		},
	} {
		for _, dropsEnabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s开掉宝%t", name, dropsEnabled), func(t *testing.T) {
				scheduler := newTestScheduler(t, testSchedulerOptions{refresher: &fakeRefresher{
					refreshFunc: func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
						return snapshotWith(9, 0), nil
					},
				}})
				t.Cleanup(scheduler.cancelMaintenance)
				scheduler.snapshot = snapshotWith(5, 25)
				channel := progressLogChannel(1, rust)
				channel.Stream.DropsEnabled = dropsEnabled
				trackChannels(scheduler, channel)
				scheduler.watch(1)

				if err := report(scheduler); err != nil {
					t.Fatalf("handleInventoryFetch 返回错误: %v", err)
				}
				if minutes := scheduler.snapshot.Drops["campaign-drop"].CurrentMinutes(); minutes != 9 {
					t.Fatalf("应以 Twitch 报告的 9 分钟为准，实际 %d", minutes)
				}
				if at := scheduler.StatusSnapshot().LastProgressAt; !at.Equal(now) {
					t.Fatalf("分钟增长应算进展: %s", at)
				}
			})
		}
	}
}

// 补满的活动不能挂，没查全时沿用下来又不清掉，就会一直空闲
func TestIncompleteRefreshDiscardsEstimate(t *testing.T) {
	t.Parallel()
	now := testTime()
	scheduler := newTestScheduler(t, testSchedulerOptions{refresher: &fakeRefresher{
		refreshFunc: func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
			return inventory.Snapshot{Incomplete: []string{"campaign"}}, nil
		},
	}})
	t.Cleanup(scheduler.cancelMaintenance)
	scheduler.snapshot = snapshotFromCampaigns(mustCampaign(t, campaignSpecWithDrop("campaign", rust, now.Add(-time.Hour), now.Add(time.Hour), nil,
		domain.TimedDropSpec{RequiredMinutes: 30, RealCurrentMinutes: 5, ExtraCurrentMinutes: 25})))

	if _, err := scheduler.handleInventoryFetch(t.Context()); err != nil {
		t.Fatalf("handleInventoryFetch 返回错误: %v", err)
	}
	if drop := scheduler.snapshot.Drops["campaign-drop"]; drop == nil || drop.CurrentMinutes() != 5 {
		t.Fatalf("应沿用活动并清掉补的分钟: %+v", drop)
	}
}

func TestRefreshedMinutesCountOnlyForWatchedCampaigns(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		game       domain.Game
		reward     bool
		notWatched bool
		advanced   bool
	}{
		"当前频道能挂的活动":    {game: rust, advanced: true},
		"换台之前挂的其他游戏":   {game: apex},
		"本地计时后存下的奖励活动": {game: rust, reward: true},
		"没有在看":         {game: rust, notWatched: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := testTime()
			snapshotWith := func(minutes int) inventory.Snapshot {
				spec := campaignSpecWithDrop("campaign", test.game, now.Add(-time.Hour), now.Add(time.Hour), nil, domain.TimedDropSpec{RealCurrentMinutes: minutes})
				spec.IsRewardCampaign = test.reward
				return snapshotFromCampaigns(mustCampaign(t, spec))
			}
			scheduler := newTestScheduler(t, testSchedulerOptions{refresher: &fakeRefresher{
				refreshFunc: func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
					return snapshotWith(9), nil
				},
			}})
			t.Cleanup(scheduler.cancelMaintenance)
			scheduler.snapshot = snapshotWith(5)
			trackChannels(scheduler, progressLogChannel(1, rust))
			if !test.notWatched {
				scheduler.watch(1)
			}

			if _, err := scheduler.handleInventoryFetch(t.Context()); err != nil {
				t.Fatalf("handleInventoryFetch 返回错误: %v", err)
			}
			if advanced := !scheduler.StatusSnapshot().LastProgressAt.IsZero(); advanced != test.advanced {
				t.Fatalf("是否算作进展不匹配: got=%t want=%t", advanced, test.advanced)
			}
		})
	}
}

func TestStatusKeepsLastRealProgress(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newStallBackend()
		backend.idleSession = sameMinutes
		backend.uncounted = map[int64]outage{1: {from: 6 * time.Minute, to: always.to}, 2: always}
		scheduler := backend.start(t)
		assertLastProgress := func() {
			t.Helper()
			if at := scheduler.StatusSnapshot().LastProgressAt.Sub(backend.startedAt); at < 5*time.Minute || at > 7*time.Minute {
				t.Fatalf("应是 Twitch 最后一次报告分钟增加的时刻: %s", at)
			}
		}

		advanceClock(6*time.Minute + stallDecidedBy + time.Minute)
		assertWatching(t, scheduler, 2)
		assertLastProgress()

		for id := range int64(2) {
			backend.update(id+1, func(channel *liveChannel) { channel.offline = true })
			backend.pubsub.push(t, fmt.Sprintf("video-playback-by-id.%d", id+1), `{"type":"stream-down"}`)
		}
		advanceClock(time.Minute)
		assertWatching(t, scheduler, 0)
		assertLastProgress()
	})
}
