package inventory

import (
	"slices"
	"sort"
	"time"

	"twitchdropsminergo/internal/domain"
)

// Complete 表示查到的活动都是完整的，库存和已领奖励也没有缺
func (s Snapshot) Complete() bool {
	return !s.StartedUnknown && len(s.Incomplete) == 0
}

// Unknown 表示普通活动这次没查全，不能当成已下架或没有进展
func (s Snapshot) Unknown(campaignID string) bool {
	return s.Campaigns[campaignID] == nil && (s.StartedUnknown || slices.Contains(s.Incomplete, campaignID))
}

// WithPrevious 用 previous 中的活动补上这次没查全的，它们的进度和领取状态随之保留。
// 奖励活动不来自库存，由刷新器自己沿用，不在这里补
func (s Snapshot) WithPrevious(previous Snapshot, now time.Time, options RefreshOptions) Snapshot {
	campaigns := slices.Clone(s.Inventory)
	for id, campaign := range previous.Campaigns {
		if !campaign.IsRewardCampaign && s.Unknown(id) {
			campaigns = append(campaigns, campaign)
		}
	}
	if len(campaigns) == len(s.Inventory) {
		return s
	}
	merged := buildSnapshot(campaigns, now, options)
	merged.Incomplete, merged.StartedUnknown = s.Incomplete, s.StartedUnknown
	return merged
}

func buildSnapshot(campaigns []*domain.DropsCampaign, now time.Time, options RefreshOptions) Snapshot {
	sortCampaigns(campaigns, now, options.EnableBadgesEmotes)
	snapshot := Snapshot{
		Inventory: make([]*domain.DropsCampaign, 0, len(campaigns)),
		Campaigns: make(map[string]*domain.DropsCampaign, len(campaigns)),
		Drops:     make(map[string]*domain.TimedDrop),
	}

	nextHour := now.Add(time.Hour)
	triggerSet := make(map[time.Time]struct{})
	for _, campaign := range campaigns {
		if campaign == nil {
			continue
		}

		snapshot.Inventory = append(snapshot.Inventory, campaign)
		snapshot.Campaigns[campaign.ID] = campaign
		for _, drop := range campaign.Drops() {
			snapshot.Drops[drop.ID] = drop
		}

		if campaign.CanEarnWithin(now, nextHour, options.EnableBadgesEmotes) {
			for _, trigger := range campaign.TimeTriggers() {
				if trigger.After(now) {
					triggerSet[trigger] = struct{}{}
				}
			}
		}
	}

	snapshot.MaintenanceTriggers = make([]time.Time, 0, len(triggerSet))
	for trigger := range triggerSet {
		snapshot.MaintenanceTriggers = append(snapshot.MaintenanceTriggers, trigger)
	}
	sort.Slice(snapshot.MaintenanceTriggers, func(i int, j int) bool {
		return snapshot.MaintenanceTriggers[i].Before(snapshot.MaintenanceTriggers[j])
	})

	return snapshot
}

func sortCampaigns(campaigns []*domain.DropsCampaign, now time.Time, enableBadgesEmotes bool) {
	sort.SliceStable(campaigns, func(i int, j int) bool {
		return campaigns[i].ID < campaigns[j].ID
	})
	sort.SliceStable(campaigns, func(i int, j int) bool {
		return campaigns[i].ActiveAt(now) && !campaigns[j].ActiveAt(now)
	})
	sort.SliceStable(campaigns, func(i int, j int) bool {
		return campaignSortTime(campaigns[i], now).Before(campaignSortTime(campaigns[j], now))
	})
	sort.SliceStable(campaigns, func(i int, j int) bool {
		return campaigns[i].Eligible(enableBadgesEmotes) && !campaigns[j].Eligible(enableBadgesEmotes)
	})
}

func campaignSortTime(campaign *domain.DropsCampaign, now time.Time) time.Time {
	if campaign != nil && campaign.UpcomingAt(now) {
		return campaign.StartsAt
	}
	if campaign == nil {
		return time.Time{}
	}
	return campaign.EndsAt
}
