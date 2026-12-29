package scheduler

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/watch"
)

// campaignsFor 每个游戏一个不限频道的活动，排在前面的先结束，优先级更高
func campaignsFor(games ...domain.Game) func(time.Time) []domain.CampaignSpec {
	return func(startedAt time.Time) []domain.CampaignSpec {
		specs := make([]domain.CampaignSpec, 0, len(games))
		for index, game := range games {
			specs = append(specs, campaignSpec(startedAt, "campaign-"+game.Slug(), game, startedAt.Add(-time.Hour), startedAt.Add(time.Duration(72+index)*time.Hour), nil))
		}
		return specs
	}
}

// restrictedCampaign 是只限 channelIDs 的 Rust 活动
func restrictedCampaign(startedAt time.Time, duration time.Duration, channelIDs ...int64) domain.CampaignSpec {
	var allowed []domain.Channel
	for _, channelID := range channelIDs {
		allowed = append(allowed, domain.Channel{ID: channelID, Login: strconv.FormatInt(channelID, 10), ACLBased: true})
	}
	return campaignSpec(startedAt, "campaign-restricted", rust, startedAt.Add(-time.Hour), startedAt.Add(duration), allowed)
}

func (b *channelBackend) assertSubscribed(t *testing.T, channelIDs ...int64) {
	t.Helper()
	want := []string{"onsite-notifications.1", "user-drop-events.1"}
	for _, channelID := range channelIDs {
		want = append(want, fmt.Sprintf("broadcast-settings-update.%d", channelID), fmt.Sprintf("video-playback-by-id.%d", channelID))
	}
	slices.Sort(want)
	if subscribed := b.pubsub.subscribedKeys(); !slices.Equal(subscribed, want) {
		t.Fatalf("订阅不匹配: got=%v want=%v", subscribed, want)
	}
}

func assertWatching(t *testing.T, scheduler *Scheduler, channelID int64) {
	t.Helper()
	if watching := scheduler.WatchingChannelID(); watching != channelID {
		t.Fatalf("观看频道不匹配: got=%d want=%d", watching, channelID)
	}
}

func TestFailedDirectoryDoesNotBlockOtherGames(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &channelBackend{
			campaigns:       campaignsFor(apex, rust),
			channels:        map[int64]liveChannel{1: {game: apex, viewers: 900}, 2: {game: rust, viewers: 500}, 3: {game: rust, viewers: 100}},
			directoryOutage: map[string]outage{"apex": {to: 30 * time.Second}},
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		const fetchedAt = 2 * directoryQueryDuration
		advanceClock(fetchedAt)
		assertWatching(t, scheduler, 2)
		backend.assertSubscribed(t, 2, 3)
		if lastError := scheduler.StatusSnapshot().LastError; !strings.Contains(lastError, "Apex") || strings.Contains(lastError, "Rust") {
			t.Fatalf("错误应指出失败的是哪个游戏: %q", lastError)
		}
		if count := strings.Count(backend.logs.String(), errOutage.Error()); count != 1 {
			t.Fatalf("同一次失败应只记录一次，实际 %d 次: %s", count, backend.logs)
		}

		advanceClock(DefaultErrorRetryDelay + fetchedAt)
		assertWatching(t, scheduler, 1)
		backend.assertSubscribed(t, 1, 2, 3)
		if lastError := scheduler.StatusSnapshot().LastError; lastError != "" {
			t.Fatalf("目录恢复后应清除错误: %q", lastError)
		}
	})
}

func TestDirectoryOutageKeepsCurrentChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		down := outage{from: 15 * time.Minute, to: 25 * time.Minute}
		backend := &channelBackend{
			campaigns:       campaignsFor(rust, apex),
			channels:        map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: rust, viewers: 500}, 3: {game: apex, viewers: 100}},
			directoryOutage: map[string]outage{"rust": down, "apex": down},
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(23 * time.Minute)
		if scheduler.StatusSnapshot().LastError == "" {
			t.Fatal("前置条件: 目录查询应正在失败")
		}
		if gap := backend.maxHeartbeatGap(1, time.Minute, backend.elapsed()); gap > DefaultWatchInterval {
			t.Fatalf("目录查询失败期间心跳中断了 %s", gap)
		}
		backend.assertSubscribed(t, 1, 2, 3)

		backend.update(1, func(channel *liveChannel) { channel.offline = true })
		backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-down"}`)
		synctest.Wait()
		assertWatching(t, scheduler, 2)
	})
}

func TestPeriodicRefreshKeepsCurrentChannel(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change       func(*liveChannel)
		batchOutage  outage
		wantWatching int64
	}{
		"仍在目录中":       {change: func(*liveChannel) {}, wantWatching: 1},
		"掉出目录前几名":     {change: func(channel *liveChannel) { channel.unlisted = true }, wantWatching: 1},
		"已下播但没有收到事件":  {change: func(channel *liveChannel) { channel.offline = true }, wantWatching: 2},
		"掉出目录且单独查询失败": {change: func(channel *liveChannel) { channel.unlisted = true }, batchOutage: outage{to: time.Hour}, wantWatching: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &channelBackend{
					campaigns:   campaignsFor(rust),
					channels:    map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: rust, viewers: 500}},
					batchOutage: test.batchOutage,
				}
				scheduler := startScheduler(t, backend.newScheduler(t))

				advanceClock(DefaultMaintenanceReload - 10*time.Second)
				assertWatching(t, scheduler, 1)
				backend.update(1, test.change)
				backend.update(2, func(channel *liveChannel) { channel.viewers = 5000 })

				advanceClock(5 * time.Minute)
				assertWatching(t, scheduler, test.wantWatching)
				if test.wantWatching == 2 {
					backend.assertSubscribed(t, 2)
				} else if gap := backend.maxHeartbeatGap(1, time.Minute, backend.elapsed()); gap > DefaultWatchInterval {
					t.Fatalf("刷新使心跳中断了 %s", gap)
				}
				if lastError := scheduler.StatusSnapshot().LastError; lastError != "" {
					t.Fatalf("当前频道查不到不算拉取失败: %q", lastError)
				}
			})
		})
	}
}

func TestRestrictedChannelStaysPreferredWhenListedInDirectory(t *testing.T) {
	t.Parallel()
	for name, unlistedAfterwards := range map[string]bool{"活动结束后仍在目录中": false, "活动结束后掉出目录": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &channelBackend{
					campaigns: func(startedAt time.Time) []domain.CampaignSpec {
						return append(campaignsFor(rust)(startedAt), restrictedCampaign(startedAt, 30*time.Minute, 1))
					},
					channels: map[int64]liveChannel{1: {game: rust, viewers: 10}, 2: {game: rust, viewers: 900}},
				}
				scheduler := startScheduler(t, backend.newScheduler(t))

				advanceClock(25 * time.Minute)
				assertWatching(t, scheduler, 1)
				if !trackedChannel(scheduler, 1).ACLBased || trackedChannel(scheduler, 2).ACLBased {
					t.Fatalf("只有名单里的频道是限定频道: %+v", scheduler.tracker.Channels())
				}

				backend.update(1, func(channel *liveChannel) { channel.unlisted = unlistedAfterwards })
				advanceClock(20 * time.Minute)
				assertWatching(t, scheduler, 1)
				if trackedChannel(scheduler, 1).ACLBased {
					t.Fatal("活动结束后应变回普通频道")
				}
			})
		})
	}
}

func TestStreamDownDuringFetchIsKept(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const trigger = 5 * time.Minute
		backend := &channelBackend{
			campaigns: campaignsFor(rust),
			channels:  map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: rust, viewers: 500}},
			triggers:  []time.Duration{trigger},
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(trigger + 2*time.Second)
		backend.update(1, func(channel *liveChannel) { channel.offline = true })
		backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-down"}`)

		advanceClock(directoryQueryDuration)
		if channel := trackedChannel(scheduler, 1); channel.Online() {
			t.Fatalf("查询期间收到的下播不应被更早的结果覆盖: %+v", channel.Stream)
		}
		assertWatching(t, scheduler, 2)
	})
}

func TestFailedRestrictedChannelQueryIsRetried(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		batchOutage   outage
		channelOutage outage
		wantError     bool
		watchedAt     time.Duration
	}{
		"整批失败":   {batchOutage: outage{to: 30 * time.Second}, wantError: true, watchedAt: DefaultErrorRetryDelay + 3*batchQueryDuration},
		"个别频道失败": {channelOutage: outage{to: 90 * time.Second}, watchedAt: watch.DefaultOnlineDelay + batchQueryDuration + 2*singleQueryDuration},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &channelBackend{
					campaigns: func(startedAt time.Time) []domain.CampaignSpec {
						return []domain.CampaignSpec{restrictedCampaign(startedAt, 72*time.Hour, 1, 2)}
					},
					channels:      map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: rust, offline: true}},
					batchOutage:   test.batchOutage,
					channelOutage: map[string]outage{"1": test.channelOutage},
				}
				scheduler := startScheduler(t, backend.newScheduler(t))

				advanceClock(30 * time.Second)
				assertWatching(t, scheduler, 0)
				backend.assertSubscribed(t, 1, 2)
				if lastError := scheduler.StatusSnapshot().LastError; (lastError != "") != test.wantError {
					t.Fatalf("错误状态不匹配: %q", lastError)
				}

				advanceClock(test.watchedAt - backend.elapsed())
				assertWatching(t, scheduler, 1)
				if lastError := scheduler.StatusSnapshot().LastError; lastError != "" {
					t.Fatalf("查到后不应再有错误: %q", lastError)
				}
			})
		})
	}
}

func TestPendingChannelSurvivesMaintenanceTrigger(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const streamUpAt = 9 * time.Minute
		backend := &channelBackend{
			campaigns: campaignsFor(rust),
			channels:  map[int64]liveChannel{1: {game: rust, viewers: 900}},
			triggers:  []time.Duration{streamUpAt + 30*time.Second},
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(streamUpAt - time.Minute)
		backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-down"}`)
		// 重新开播后，目录还没有列出它
		backend.update(1, func(channel *liveChannel) { channel.unlisted = true })
		advanceClock(time.Minute)
		backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-up"}`)

		advanceClock(time.Minute)
		if channel := trackedChannel(scheduler, 1); !channel.PendingOnline() {
			t.Fatalf("待上线的频道不应被清理: %+v", channel)
		}
		advanceClock(watch.DefaultOnlineDelay)
		assertWatching(t, scheduler, 1)
	})
}

func TestFetchedChannelsAreCappedByPriority(t *testing.T) {
	t.Parallel()
	for name, directoryOutage := range map[string]map[string]outage{"来源都查到": nil, "有来源失败": {"apex": {to: time.Hour}}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &channelBackend{
					campaigns:       campaignsFor(rust, apex),
					channels:        map[int64]liveChannel{1: {game: rust, viewers: 100}, 2: {game: rust, viewers: 900}, 3: {game: rust, viewers: 500}},
					directoryOutage: directoryOutage,
				}
				scheduler := backend.newScheduler(t)
				scheduler.maxChannels = 2
				startScheduler(t, scheduler)

				advanceClock(2 * directoryQueryDuration)
				backend.assertSubscribed(t, 2, 3)
				if channels := scheduler.tracker.Channels(); len(channels) != 2 {
					t.Fatalf("超出上限的频道不应继续跟踪: %+v", channels)
				}
			})
		})
	}
}
