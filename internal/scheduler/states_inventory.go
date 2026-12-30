package scheduler

import (
	"context"

	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/inventory"
)

func (s *Scheduler) handleInventoryFetch(ctx context.Context) (State, error) {
	s.logger.Info("scheduler.inventory_refresh_started")

	s.syncRewardProgressToRefresher()
	s.pruneObservedProgress()
	if err := s.pubsub.Start(ctx); err != nil {
		return noStep, i18n.Error("scheduler.pubsub_start_failed", "error", err)
	}
	s.logger.Info("scheduler.pubsub_started")

	options := inventory.RefreshOptions{EnableBadgesEmotes: s.settingsCopy().EnableBadgesEmotes}
	snapshot, err := s.refresher.Refresh(ctx, options)
	if err != nil {
		return noStep, i18n.Error("scheduler.inventory_refresh_failed", "error", err)
	}
	s.logger.Info(
		"scheduler.inventory_refreshed",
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
	s.mu.Unlock()

	if err := s.ensureUserTopics(); err != nil {
		return noStep, i18n.Error("scheduler.user_topics_subscribe_failed", "error", err)
	}
	s.logger.Info("scheduler.inventory_loaded")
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
		s.logger.Warn("scheduler.reward_store_save_retry", "error", err)
	}
	if removed > 0 {
		s.logger.Info("scheduler.expired_reward_completions_removed", "removed_count", removed)
	}
	aware, ok := s.refresher.(rewardProgressAwareRefresher)
	if !ok {
		return
	}
	aware.UpdateRewardProgress(s.rewardProgress.Snapshot())
}

func (s *Scheduler) handleGamesUpdate(ctx context.Context) State {
	ready := s.readyDrops(s.nowUTC())
	s.logger.Info("scheduler.game_selection_started", "ready_drop_count", len(ready), "claim_timeout", s.mutationTimeout.String())

	claimResult := s.claimReadyDrops(ctx, ready)
	s.logger.Info(
		"scheduler.ready_drops_processed",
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
	s.logger.Info("scheduler.games_selected", "wanted_game_count", len(wantedGames))

	s.restartWatching()
	return stepAfter(StateGamesUpdate)
}
