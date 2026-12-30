package scheduler

import (
	"sync"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/inventory"
)

const saveWarningInterval = 20 * time.Minute

// saveWarning 按间隔放行同一份进度的保存失败告警，保存每分钟都会重试，逐次告警会刷屏
type saveWarning struct {
	mu     sync.Mutex
	nextAt time.Time
}

func (w *saveWarning) allow(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if now.Before(w.nextAt) {
		return false
	}
	w.nextAt = now.Add(saveWarningInterval)
	return true
}

func (s *Scheduler) processDropProgress(message dropEventMessage) {
	if !s.applyDropProgress(s.nowUTC(), s.currentWatchingChannel(), message.Data.DropID, message.Data.CurrentProgressMin) {
		return
	}

	attrs := []any{
		"drop_id", message.Data.DropID,
		"current_minutes", message.Data.CurrentProgressMin,
		"required_minutes", message.Data.RequiredProgressMin,
	}
	attrs = append(attrs, s.watchProgressAttrs(message.Data.DropID)...)
	s.logger.Info("scheduler.drop_progress_received", attrs...)
}

// applyDropProgress 写入 Twitch 报告的分钟，返回分钟有没有增长。没有会话时掉宝 ID 为空，只清掉本地补的分钟
func (s *Scheduler) applyDropProgress(now time.Time, channel *domain.Channel, dropID string, currentMinutes int) bool {
	if channel == nil {
		return false
	}
	campaignID, expiresAt, advanced := s.observeDropProgress(now, channel, dropID, currentMinutes)
	if advanced {
		s.recordObservedMinutes(campaignID, dropID, currentMinutes, expiresAt, now)
	}
	return advanced
}

func (s *Scheduler) observeDropProgress(now time.Time, channel *domain.Channel, dropID string, currentMinutes int) (string, time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.discardEstimatesLocked()
	drop := s.snapshot.Drops[dropID]
	if drop == nil || !drop.CanEarn(now, channel, s.settings.EnableBadgesEmotes, false) {
		return "", time.Time{}, false
	}

	campaign := drop.Campaign
	previousMinutes := drop.RealCurrentMinutes
	campaign.ObserveMinutes(drop, currentMinutes)
	s.logDropOverviewLocked(campaign, campaign.FirstEarnableDrop(now, channel, s.settings.EnableBadgesEmotes, false))
	if drop.RealCurrentMinutes <= previousMinutes {
		return "", time.Time{}, false
	}
	s.recordAdvanceLocked(campaign, channel.ID, now)
	return campaign.ID, drop.EndsAt, true
}

// bookRewardMinute 给频道上的奖励活动计一分钟，返回是否因此完成。奖励活动只有本地计时，计满一分钟就是进展
func (s *Scheduler) bookRewardMinute(channel *domain.Channel) bool {
	now := s.nowUTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	campaign := s.watchedCampaignLocked(now, channel)
	if campaign == nil || !campaign.IsRewardCampaign {
		return false
	}
	completed := campaign.BumpMinutes(now, channel, s.settings.EnableBadgesEmotes, false)
	s.logDropOverviewLocked(campaign, campaign.FirstEarnableDrop(now, channel, s.settings.EnableBadgesEmotes, false))
	s.recordAdvanceLocked(campaign, channel.ID, now)
	if completed {
		return s.recordRewardCompletedLocked(campaign, now)
	}
	s.recordRewardPartialProgressLocked(campaign, now)
	return false
}

// estimateMinute 在查不到真实进度时给普通活动补一分钟
func (s *Scheduler) estimateMinute(channel *domain.Channel) {
	now := s.nowUTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	campaign := s.activeCampaignLocked(now, channel)
	if campaign == nil || campaign.IsRewardCampaign {
		return
	}
	campaign.BumpMinutes(now, channel, s.settings.EnableBadgesEmotes, false)
	s.logDropOverviewLocked(campaign, campaign.FirstEarnableDrop(now, channel, s.settings.EnableBadgesEmotes, false))
}

// discardEstimatesLocked 清掉给普通活动补的分钟。Twitch 有答复就以它为准，补满的掉宝也要能写入真实分钟
func (s *Scheduler) discardEstimatesLocked() {
	for _, drop := range s.snapshot.Drops {
		if !drop.Campaign.IsRewardCampaign {
			drop.ExtraCurrentMinutes = 0
		}
	}
}

// creditRefreshedMinutesLocked 把新库存带来的分钟增长算作当前频道的进展，之后的查询看不到这部分增长。
// 当前频道推进不了的活动不算，那是换台之前挂的；奖励活动的分钟只来自本地，也不算。
// 返回频道上能推进的活动是否都查到了，Twitch 可能在给没查到的计时，这时不能断定没有进展
func (s *Scheduler) creditRefreshedMinutesLocked(snapshot inventory.Snapshot, watching *domain.Channel, now time.Time) (answered bool) {
	answered = true
	for id, known := range s.snapshot.Campaigns {
		if known.IsRewardCampaign || !known.CanEarn(now, watching, s.settings.EnableBadgesEmotes, false) {
			continue
		}
		if snapshot.Unknown(id) {
			answered = false
		}
		for _, drop := range known.Drops() {
			if refreshed := snapshot.Drops[drop.ID]; refreshed != nil && refreshed.RealCurrentMinutes > drop.RealCurrentMinutes {
				s.recordAdvanceLocked(known, watching.ID, now)
			}
		}
	}
	return answered
}

func (s *Scheduler) recordRewardPartialProgressLocked(campaign *domain.DropsCampaign, now time.Time) {
	if s.rewardProgress == nil {
		return
	}
	for _, drop := range campaign.Drops() {
		if drop == nil || drop.IsClaimed || drop.CurrentMinutes() <= 0 {
			continue
		}
		if _, err := s.rewardProgress.RecordPartialProgress(campaign.ID, drop.ID, drop.CurrentMinutes(), now, campaign.EndsAt); err != nil && s.rewardSaveWarning.allow(now) {
			s.logger.Warn("scheduler.reward_progress_save_retry", "campaign_id", campaign.ID, "drop_id", drop.ID, "error", err)
		}
	}
}

// mergeRewardProgressLocked 保留请求期间新增的本地分钟，只合并同一活动时间窗
func (s *Scheduler) mergeRewardProgressLocked(snapshot inventory.Snapshot, now time.Time) {
	for id, current := range s.snapshot.Campaigns {
		next := snapshot.Campaigns[id]
		if current == nil || next == nil || !current.IsRewardCampaign || !next.IsRewardCampaign ||
			!current.StartsAt.Equal(next.StartsAt) || !current.EndsAt.Equal(next.EndsAt) || !now.Before(next.EndsAt) {
			continue
		}
		for _, previousDrop := range current.Drops() {
			if previousDrop == nil {
				continue
			}
			drop := next.Drop(previousDrop.ID)
			if drop == nil || !drop.StartsAt.Equal(previousDrop.StartsAt) || !drop.EndsAt.Equal(previousDrop.EndsAt) || !now.Before(drop.EndsAt) {
				continue
			}
			if previousDrop.IsClaimed {
				drop.MarkClaimed()
			} else if previousDrop.CurrentMinutes() > drop.CurrentMinutes() {
				next.ObserveMinutes(drop, previousDrop.CurrentMinutes())
			}
		}
	}
}

func (s *Scheduler) recordRewardCompletedLocked(campaign *domain.DropsCampaign, now time.Time) bool {
	if s == nil || s.rewardProgress == nil || campaign == nil || !campaign.IsRewardCampaign {
		return false
	}

	for _, drop := range campaign.Drops() {
		if drop == nil || drop.CurrentMinutes() < drop.RequiredMinutes {
			continue
		}
		if _, err := s.rewardProgress.RecordCompletion(campaign.ID, drop.ID, drop.CurrentMinutes(), now, campaign.EndsAt); err != nil {
			s.logger.Warn("scheduler.reward_completion_save_retry", "campaign_id", campaign.ID, "drop_id", drop.ID, "error", err)
		}
		drop.MarkClaimed()
		s.logger.Info(
			"scheduler.reward_campaign_completed",
			"campaign_id", campaign.ID,
			"drop_id", drop.ID,
			"reward", drop.Name,
			"redeem_url", campaign.LinkURL,
		)
	}
	if aware, ok := s.refresher.(rewardProgressAwareRefresher); ok {
		aware.UpdateRewardProgress(s.rewardProgress.Snapshot())
	}
	return true
}

func (s *Scheduler) recordObservedMinutes(campaignID string, dropID string, minutes int, expiresAt time.Time, now time.Time) {
	if s.watchProgress == nil {
		return
	}
	if err := s.watchProgress.Record(campaignID, dropID, minutes, expiresAt); err != nil && s.watchSaveWarning.allow(now) {
		s.logger.Warn("scheduler.watch_progress_save_retry", "campaign_id", campaignID, "drop_id", dropID, "error", err)
	}
}

func (s *Scheduler) seedObservedProgress(snapshot inventory.Snapshot) {
	if s.watchProgress == nil {
		return
	}

	seeded := 0
	for _, entry := range s.watchProgress.Snapshot() {
		campaign := snapshot.Campaigns[entry.CampaignID]
		drop := campaign.Drop(entry.DropID)
		if drop == nil {
			continue
		}
		if campaign.ObserveMinutes(drop, entry.MinutesWatched) {
			seeded++
		}
	}
	if seeded > 0 {
		s.logger.Info("scheduler.watch_progress_restored", "drop_count", seeded)
	}
}

func (s *Scheduler) pruneObservedProgress() {
	if s.watchProgress == nil {
		return
	}

	now := s.nowUTC()
	removed, err := s.watchProgress.PruneExpired(now)
	if err != nil && s.watchSaveWarning.allow(now) {
		s.logger.Warn("scheduler.watch_progress_save_retry", "error", err)
	}
	if removed > 0 {
		s.logger.Info("scheduler.expired_watch_progress_removed", "removed_count", removed)
	}
}
