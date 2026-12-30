package scheduler

import (
	"cmp"
	"sort"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
)

func (s *Scheduler) ActiveCampaign(channel *domain.Channel) *domain.DropsCampaign {
	if s == nil {
		return nil
	}
	if channel == nil {
		channel = s.currentWatchingChannel()
	}
	if channel == nil {
		return nil
	}

	now := s.nowUTC()
	s.mu.RLock()
	defer s.mu.RUnlock()
	active := s.activeCampaignLocked(now, channel)
	if active == nil {
		return nil
	}
	cloned, err := cloneCampaign(active)
	if err != nil {
		s.logger.Warn("scheduler.campaign_copy_failed", "campaign_id", active.ID, "error", err)
	}
	return cloned
}

func campaignAllowed(campaign *domain.DropsCampaign, settings config.Settings) bool {
	return campaign != nil &&
		!stringInList(campaign.Game.Name, settings.Exclude) &&
		(settings.PriorityMode != config.PriorityOnly || stringInList(campaign.Game.Name, settings.Priority))
}

// campaignCountsLocked 返回要挂的活动此刻能不能在频道上推进，没开掉宝的频道不计普通活动。
// 开没开掉宝只看目录，不一定准，收到的真实进度不受它限制
func (s *Scheduler) campaignCountsLocked(campaign *domain.DropsCampaign, now time.Time, channel *domain.Channel) bool {
	if !campaignAllowed(campaign, s.settings) || !campaign.CanEarn(now, channel, s.settings.EnableBadgesEmotes, false) {
		return false
	}
	return campaign.Game.IsSpecial() ||
		gameInList(campaign.Game, s.wantedGames) &&
			(campaign.IsRewardCampaign || len(campaign.AllowedChannels) > 0 || channel.Stream.DropsEnabled)
}

// activeCampaignLocked 返回此刻在频道上挂的活动：没有停滞的优先，再看剩余分钟
func (s *Scheduler) activeCampaignLocked(now time.Time, channel *domain.Channel) *domain.DropsCampaign {
	stall := s.records[channel.ID].stall
	var selected *domain.DropsCampaign
	for _, campaign := range s.snapshot.Inventory {
		if s.campaignCountsLocked(campaign, now, channel) &&
			(selected == nil || cmp.Or(
				stall.on(campaign).at.Compare(stall.on(selected).at),
				cmp.Compare(campaign.RemainingMinutes(), selected.RemainingMinutes()),
				cmp.Compare(campaign.ID, selected.ID),
			) < 0) {
			selected = campaign
		}
	}
	return selected
}

func (s *Scheduler) computeWantedGames(now time.Time) []domain.Game {
	settings := s.settingsCopy()
	snapshot := s.snapshotCopy()

	campaigns := append([]*domain.DropsCampaign(nil), snapshot.Inventory...)
	if settings.PriorityMode == config.SmartBalance {
		return computeSmartWantedGames(campaigns, now, settings)
	}

	return computeSortedWantedGames(campaigns, now, settings)
}

func computeSortedWantedGames(campaigns []*domain.DropsCampaign, now time.Time, settings config.Settings) []domain.Game {
	if settings.PriorityMode != config.PriorityOnly {
		switch settings.PriorityMode {
		case config.EndingSoonest:
			sort.SliceStable(campaigns, func(i, j int) bool {
				return campaigns[i].EndsAt.Before(campaigns[j].EndsAt)
			})
		case config.LowAvailabilityFirst:
			sort.SliceStable(campaigns, func(i, j int) bool {
				return campaigns[i].Availability(now) < campaigns[j].Availability(now)
			})
		}
	}
	sort.SliceStable(campaigns, func(i, j int) bool {
		return priorityNameIndex(campaigns[i].Game.Name, settings.Priority) < priorityNameIndex(campaigns[j].Game.Name, settings.Priority)
	})

	wanted := make([]domain.Game, 0)
	for _, campaign := range campaigns {
		if !campaignAllowed(campaign, settings) ||
			gameInList(campaign.Game, wanted) ||
			campaignSkip(campaign, now, settings).reason != notSkipped {
			continue
		}
		wanted = append(wanted, campaign.Game)
	}
	return wanted
}

// watchedCampaignLocked 返回频道上正在挂的活动，包括已看满、还没记录完成的奖励活动
func (s *Scheduler) watchedCampaignLocked(now time.Time, channel *domain.Channel) *domain.DropsCampaign {
	return cmp.Or(s.activeCampaignLocked(now, channel), s.pendingRewardCompletionCampaignLocked(now, channel))
}

func (s *Scheduler) pendingRewardCompletionCampaignLocked(now time.Time, channel *domain.Channel) *domain.DropsCampaign {
	var selected *domain.DropsCampaign
	for _, campaign := range s.snapshot.Inventory {
		if !campaignAllowed(campaign, s.settings) || !campaign.CanRecordRewardCompletion(now, channel, s.settings.EnableBadgesEmotes, false) {
			continue
		}
		if selected == nil ||
			campaign.RemainingMinutes() < selected.RemainingMinutes() ||
			(campaign.RemainingMinutes() == selected.RemainingMinutes() && campaign.ID < selected.ID) {
			selected = campaign
		}
	}
	return selected
}

func (s *Scheduler) campaignCanEarn(campaignID string, channel *domain.Channel) bool {
	now := s.nowUTC()

	s.mu.RLock()
	defer s.mu.RUnlock()

	campaign := s.snapshot.Campaigns[campaignID]
	if !campaignAllowed(campaign, s.settings) {
		return false
	}
	return campaign.CanEarn(now, channel, s.settings.EnableBadgesEmotes, false)
}
