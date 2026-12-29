package scheduler

import (
	"context"
	"fmt"

	"twitchdropsminergo/internal/inventory"
)

func (s *Scheduler) handleInventoryFetch(ctx context.Context) (State, error) {
	s.logger.Info("开始刷新 inventory")

	s.syncRewardProgressToRefresher()
	s.pruneObservedProgress()
	if err := s.pubsub.Start(ctx); err != nil {
		return noStep, fmt.Errorf("启动 PubSub 失败: %w", err)
	}
	s.logger.Info("PubSub 已启动，开始校验认证并拉取 inventory")

	options := inventory.RefreshOptions{EnableBadgesEmotes: s.settingsCopy().EnableBadgesEmotes}
	snapshot, err := s.refresher.Refresh(ctx, options)
	if err != nil {
		return noStep, fmt.Errorf("刷新 inventory 失败: %w", err)
	}
	s.logger.Info(
		"inventory 刷新完成",
		"campaign_count", len(snapshot.Campaigns),
		"drop_count", len(snapshot.Drops),
		"maintenance_trigger_count", len(snapshot.MaintenanceTriggers),
	)
	s.seedObservedProgress(snapshot)

	watching := s.currentWatchingChannel()
	now := s.nowUTC()
	s.mu.Lock()
	// 提前再查一次，只补一次，持续没查全时不能每分钟都重查全部活动
	needsRetry := !snapshot.Complete() && s.snapshot.Complete()
	s.discardEstimatesLocked()
	if watching != nil {
		if s.creditRefreshedMinutesLocked(snapshot, watching, now) {
			s.judgeStallLocked(watching.ID, now)
		} else if s.stallDueLocked(watching.ID) {
			// 重新计时，否则满时限后每分钟都要再刷新一次
			s.updateRecordLocked(watching.ID, now, func(record *channelRecord) { record.idle = 0 })
		}
	}
	s.mergeRewardProgressLocked(snapshot, now)
	s.keepClaimsLocked(snapshot)
	snapshot = snapshot.WithPrevious(s.snapshot, now, options)
	s.snapshot = snapshot
	s.pruneUnclaimedDropsLocked()
	s.pruneChannelRecordsLocked(now)
	s.inventoryInitialized = true
	s.mu.Unlock()

	if err := s.ensureUserTopics(); err != nil {
		return noStep, fmt.Errorf("订阅用户 PubSub topic 失败: %w", err)
	}
	s.logger.Info("inventory 已装载，准备进入游戏筛选阶段")
	s.restartMaintenance(ctx, snapshot.MaintenanceTriggers)
	if needsRetry {
		s.requestStepAfter(StateInventoryFetch, s.errorRetryDelay)
	}
	return stepAfter(StateInventoryFetch), nil
}

func (s *Scheduler) syncRewardProgressToRefresher() {
	if s == nil || s.rewardProgress == nil {
		return
	}
	now := s.nowUTC()
	removed, err := s.rewardProgress.PruneExpired(now, s.rewardPruneGrace)
	if err != nil && s.rewardSaveWarning.allow(now) {
		s.logger.Warn("保存 reward campaign 进度失败，稍后重试", "error", err)
	}
	if removed > 0 {
		s.logger.Info("已清理过期 reward campaign 完成状态", "removed_count", removed)
	}
	aware, ok := s.refresher.(rewardProgressAwareRefresher)
	if !ok {
		return
	}
	aware.UpdateRewardProgress(s.rewardProgress.Snapshot())
}

func (s *Scheduler) handleGamesUpdate(ctx context.Context) State {
	ready := s.readyDrops(s.nowUTC())
	s.logger.Info("开始处理游戏筛选阶段", "ready_drop_count", len(ready), "claim_timeout", s.mutationTimeout.String())

	claimResult := s.claimReadyDrops(ctx, ready)
	s.logger.Info(
		"待认领掉宝处理完成",
		"ready_drop_count", claimResult.Total,
		"claimed_count", claimResult.Claimed,
		"failed_count", claimResult.Failed,
	)

	previousWantedGames := s.WantedGames()
	wantedGames := s.computeWantedGames(s.nowUTC())
	s.mu.Lock()
	s.wantedGames = wantedGames
	s.mu.Unlock()
	s.logWantedGamesUpdate(previousWantedGames, wantedGames)
	s.logger.Info("游戏筛选完成", "wanted_game_count", len(wantedGames))

	s.restartWatching()
	return stepAfter(StateGamesUpdate)
}
