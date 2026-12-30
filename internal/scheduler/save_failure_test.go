package scheduler

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/inventory"
	"twitchdropsminergo/internal/progress"
	"twitchdropsminergo/internal/rewards"
	"twitchdropsminergo/internal/storage/storagetest"
)

func openWatchProgress(t *testing.T, path string) *progress.FileStore {
	t.Helper()
	store, err := progress.NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func openRewardProgress(t *testing.T, path string) *rewards.FileStore {
	t.Helper()
	store, err := rewards.NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func refreshInventory(t *testing.T, s *Scheduler) {
	t.Helper()
	if _, err := s.handleInventoryFetch(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestFinishedBadgeCampaignYieldsToNextGameWhileSavesFail(t *testing.T) {
	t.Parallel()

	now := testTime()
	path := filepath.Join(t.TempDir(), "progress.json")
	store := openWatchProgress(t, path)
	restore := storagetest.BlockSaves(t, path)

	next := domain.Game{ID: 2, Name: "Next Game"}
	// 库存不回报徽章活动的进度，每次刷新都从 0 分钟开始
	freshInventory := func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
		return snapshotFromCampaigns(
			badgeMilestoneCampaign(t, now),
			mustCampaign(t, campaignSpec(now, "campaign-next", next, now.Add(-time.Hour), now.Add(24*time.Hour), nil)),
		), nil
	}
	s := newTestScheduler(t, testSchedulerOptions{
		refresher:     &fakeRefresher{refreshFunc: freshInventory},
		watchProgress: store,
		settings: config.Settings{
			Priority:           []string{"Special Events", next.Name},
			PriorityMode:       config.PriorityOnly,
			EnableBadgesEmotes: true,
		},
	})
	t.Cleanup(s.cancelMaintenance)
	refreshInventory(t, s)
	badges := specialEventsChannel(1)
	trackChannels(s, badges, progressLogChannel(2, next))
	if !s.applyDropProgress(now, &badges, "diamond", 720) {
		t.Fatal("服务器回报的进度应被接受")
	}

	for range 2 {
		refreshInventory(t, s)
		s.wantedGames = s.computeWantedGames(now)
		if !slices.Equal(s.wantedGames, []domain.Game{next}) {
			t.Fatalf("已挂满的徽章活动不应重新进入规划: %v", s.wantedGames)
		}
		s.handleChannelSwitch()
		if got := s.WatchingChannelID(); got != 2 {
			t.Fatalf("应轮到后面的游戏: channel=%d", got)
		}
	}

	restore()
	refreshInventory(t, s)
	if entries := openWatchProgress(t, path).Snapshot(); len(entries) != 1 || entries[0].MinutesWatched != 720 {
		t.Fatalf("恢复后刷新库存时应补写进度: %#v", entries)
	}
}

func newRewardScheduler(t *testing.T, store *rewards.FileStore, logs *logBuffer) *Scheduler {
	t.Helper()
	now := testTime()
	refresher := &fakeRefresher{}
	refresher.refreshFunc = func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
		campaign := partialRewardCampaign(t, now)
		recorded := refresher.rewardProgress[campaign.ID]
		if !recorded.CompletedAt.IsZero() {
			return snapshotFromCampaigns(), nil
		}
		campaign.Drop("reward-drop").RealCurrentMinutes = recorded.MinutesWatched
		return snapshotFromCampaigns(campaign), nil
	}
	s := newTestScheduler(t, testSchedulerOptions{
		logger:         logs.logger(),
		refresher:      refresher,
		rewardProgress: store,
		settings:       config.Settings{PriorityMode: config.EndingSoonest},
	})
	s.wantedGames = []domain.Game{partialRewardCampaign(t, now).Game}
	t.Cleanup(s.cancelMaintenance)
	return s
}

func TestRewardCompletionIsAnnouncedOnceAndSavedAfterRecovery(t *testing.T) {
	t.Parallel()

	now := testTime()
	path := filepath.Join(t.TempDir(), "rewards.json")
	store := openRewardProgress(t, path)
	restore := storagetest.BlockSaves(t, path)
	logs := &logBuffer{}
	s := newRewardScheduler(t, store, logs)
	refreshInventory(t, s)
	channel := progressLogChannel(1, s.snapshot.Campaigns["reward-campaign"].Game)

	completions := 0
	for range 5 {
		if s.bookRewardMinute(&channel) {
			completions++
		}
		refreshInventory(t, s)
	}
	if completions != 1 {
		t.Fatalf("挂满后应恰好要求刷新一次，实际 %d 次", completions)
	}
	assertAnnouncedOnce := func() {
		t.Helper()
		if got := strings.Count(logs.String(), "scheduler.reward_campaign_completed"); got != 1 {
			t.Fatalf("兑换提示应出现且只出现一次，实际 %d 次:\n%s", got, logs)
		}
	}
	assertAnnouncedOnce()
	if !logs.contains("scheduler.reward_completion_save_retry") {
		t.Fatalf("完成状态没写进磁盘时应另有警告:\n%s", logs)
	}

	restore()
	refreshInventory(t, s)
	assertAnnouncedOnce()

	restarted := newRewardScheduler(t, openRewardProgress(t, path), &logBuffer{})
	refreshInventory(t, restarted)
	if wanted := restarted.computeWantedGames(now); len(wanted) != 0 {
		t.Fatalf("恢复后重启不应重挂已完成的奖励活动: %v", wanted)
	}
}

func TestPersistentSaveFailureWarnsPeriodically(t *testing.T) {
	t.Parallel()

	start := testTime()
	for name, build := range map[string]func(*testing.T, testSchedulerOptions) func(now time.Time, minutes int){
		"观看进度": func(t *testing.T, options testSchedulerOptions) func(time.Time, int) {
			path := filepath.Join(t.TempDir(), "progress.json")
			options.watchProgress = openWatchProgress(t, path)
			storagetest.BlockSaves(t, path)
			s := newTestScheduler(t, options)
			s.settings.EnableBadgesEmotes = true
			s.snapshot = snapshotFromCampaigns(badgeMilestoneCampaign(t, start))
			channel := specialEventsChannel(1)
			return func(now time.Time, minutes int) {
				s.applyDropProgress(now, &channel, "diamond", minutes)
				s.pruneObservedProgress()
			}
		},
		"奖励进度": func(t *testing.T, options testSchedulerOptions) func(time.Time, int) {
			path := filepath.Join(t.TempDir(), "rewards.json")
			options.rewardProgress = openRewardProgress(t, path)
			storagetest.BlockSaves(t, path)
			s := newTestScheduler(t, options)
			campaign := partialRewardCampaign(t, start)
			campaign.Drop("reward-drop").RequiredMinutes = 120
			s.snapshot = snapshotFromCampaigns(campaign)
			s.wantedGames = []domain.Game{campaign.Game}
			channel := progressLogChannel(1, campaign.Game)
			return func(time.Time, int) {
				s.bookRewardMinute(&channel)
				s.syncRewardProgressToRefresher()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			logs := &logBuffer{}
			now := start
			watchMinute := build(t, testSchedulerOptions{logger: logs.logger(), now: func() time.Time { return now }})
			for elapsed := range 50 {
				now = start.Add(time.Duration(elapsed) * time.Minute)
				watchMinute(now, elapsed+1)
				if got, want := strings.Count(logs.String(), "level=WARN"), elapsed/20+1; got != want {
					t.Fatalf("失败 %d 分钟后应累计 %d 条警告，实际 %d 条:\n%s", elapsed, want, got, logs)
				}
			}
		})
	}
}

func TestSaveFailureOfOneStoreDoesNotSilenceTheOther(t *testing.T) {
	t.Parallel()

	now := testTime()
	directory := t.TempDir()
	watchPath, rewardPath := filepath.Join(directory, "progress.json"), filepath.Join(directory, "rewards.json")
	watch, reward := openWatchProgress(t, watchPath), openRewardProgress(t, rewardPath)
	storagetest.BlockSaves(t, watchPath)
	storagetest.BlockSaves(t, rewardPath)
	if err := watch.Record("campaign", "drop", 1, now.Add(time.Hour)); err == nil {
		t.Fatal("观看进度应保存失败")
	}
	if _, err := reward.RecordPartialProgress("reward", "drop", 1, now, now.Add(time.Hour)); err == nil {
		t.Fatal("奖励进度应保存失败")
	}
	logs := &logBuffer{}
	s := newTestScheduler(t, testSchedulerOptions{logger: logs.logger(), watchProgress: watch, rewardProgress: reward})

	s.pruneObservedProgress()
	s.syncRewardProgressToRefresher()
	if got := strings.Count(logs.String(), "level=WARN"); got != 2 {
		t.Fatalf("两份进度都保存失败时应各告警一次，实际 %d 次:\n%s", got, logs)
	}
}
