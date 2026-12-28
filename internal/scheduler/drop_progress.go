package scheduler

import (
	"strings"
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
	if message.Data.DropID == "" {
		return
	}

	watchingChannel := s.currentWatchingChannel()
	if !s.applyDropProgress(s.nowUTC(), watchingChannel, message.Data.DropID, message.Data.CurrentProgressMin) {
		return
	}
	s.mu.Lock()
	if s.watchingChannelID == watchingChannel.ID {
		s.progressPushDeadline = s.nowUTC().Add(progressPushTimeout)
	}
	s.mu.Unlock()

	attrs := []any{
		"drop_id", message.Data.DropID,
		"current_minutes", message.Data.CurrentProgressMin,
		"required_minutes", message.Data.RequiredProgressMin,
	}
	attrs = append(attrs, s.watchProgressAttrs(message.Data.DropID)...)
	s.logger.Info("收到掉宝进度更新", attrs...)
}

func (s *Scheduler) applyDropProgress(now time.Time, channel *domain.Channel, dropID string, currentMinutes int) bool {
	if channel == nil || strings.TrimSpace(dropID) == "" {
		return false
	}

	campaignID, expiresAt, ok := s.observeDropProgress(now, channel, dropID, currentMinutes)
	if !ok {
		return false
	}
	s.recordObservedMinutes(campaignID, dropID, currentMinutes, expiresAt, now)
	return true
}

func (s *Scheduler) observeDropProgress(now time.Time, channel *domain.Channel, dropID string, currentMinutes int) (string, time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	drop := s.snapshot.Drops[dropID]
	if drop == nil || drop.Campaign == nil || !drop.CanEarn(now, channel, s.settings.EnableBadgesEmotes, false) {
		return "", time.Time{}, false
	}

	campaign := drop.Campaign
	beforeReal := drop.RealCurrentMinutes
	campaign.ObserveMinutes(drop, currentMinutes)
	s.logDropOverviewLocked(campaign, campaign.FirstEarnableDrop(now, channel, s.settings.EnableBadgesEmotes, false))
	s.lastProgressAt = now.UTC()
	if drop.RealCurrentMinutes > beforeReal {
		s.lastAdvanceAt = now.UTC()
	}
	return campaign.ID, drop.EndsAt, true
}

func (s *Scheduler) bumpActiveCampaign(now time.Time, channel *domain.Channel) (bool, bool, bool) {
	if channel == nil {
		return false, false, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	activeCampaign := s.activeCampaignLocked(now, channel)
	if activeCampaign == nil {
		activeCampaign = s.pendingRewardCompletionCampaignLocked(now, channel)
		if activeCampaign == nil {
			return false, false, false
		}
	}
	// 普通掉宝先等待真实进度，reward 活动仍需按分钟累计本地观看时间
	if now.Before(s.progressPushDeadline) && !activeCampaign.IsRewardCampaign {
		return false, false, false
	}
	// 保留不足一分钟的余数，避免轮询抖动累积；不补算长时间中断期间的整分钟
	progressAt := now.UTC()
	if !s.lastProgressAt.IsZero() && now.After(s.lastProgressAt) {
		remainder := now.Sub(s.lastProgressAt) % time.Minute
		progressAt = progressAt.Add(-remainder)
	}
	// 本地估算推进也算进度, 否则只靠本地计时的 reward 活动会被误判卡住
	if activeCampaign.IsRewardCampaign {
		completed := activeCampaign.BumpRewardMinutes(now, channel, s.settings.EnableBadgesEmotes, false)
		s.lastProgressAt = progressAt
		s.lastAdvanceAt = now.UTC()
		s.logDropOverviewLocked(activeCampaign, activeCampaign.FirstEarnableDrop(now, channel, s.settings.EnableBadgesEmotes, false))
		if completed {
			completed = s.recordRewardCompletedLocked(activeCampaign, now)
		} else {
			s.recordRewardPartialProgressLocked(activeCampaign, now)
		}
		return completed, false, true
	}

	reachedLimit := activeCampaign.BumpMinutes(now, channel, s.settings.EnableBadgesEmotes, false)
	s.lastProgressAt = progressAt
	s.logDropOverviewLocked(activeCampaign, activeCampaign.FirstEarnableDrop(now, channel, s.settings.EnableBadgesEmotes, false))
	return false, reachedLimit, true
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
			s.logger.Warn("保存 reward campaign 观看进度失败，稍后重试", "campaign_id", campaign.ID, "drop_id", drop.ID, "error", err)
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
			s.logger.Warn("保存 reward campaign 完成状态失败，稍后重试", "campaign_id", campaign.ID, "drop_id", drop.ID, "error", err)
		}
		drop.MarkClaimed()
		s.logger.Info(
			"reward campaign 已达到所需观看时间，请到兑换页面领取",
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
	if err := s.watchProgress.Record(campaignID, dropID, minutes, expiresAt, now); err != nil && s.watchSaveWarning.allow(now) {
		s.logger.Warn("保存观看进度失败，稍后重试", "campaign_id", campaignID, "drop_id", dropID, "error", err)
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
		s.logger.Info("已回灌本地记录的观看进度", "drop_count", seeded)
	}
}

func (s *Scheduler) pruneObservedProgress() {
	if s.watchProgress == nil {
		return
	}

	now := s.nowUTC()
	removed, err := s.watchProgress.PruneExpired(now)
	if err != nil && s.watchSaveWarning.allow(now) {
		s.logger.Warn("保存观看进度失败，稍后重试", "error", err)
	}
	if removed > 0 {
		s.logger.Info("已清理过期观看进度", "removed_count", removed)
	}
}
