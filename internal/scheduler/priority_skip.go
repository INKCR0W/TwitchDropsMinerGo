package scheduler

import (
	"cmp"
	"log/slog"
	"strings"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
)

type skipReason int

// 一个游戏有多个活动时说明最靠前的原因，用户动手就能挂的在前
const (
	notSkipped skipReason = iota
	skipExcluded
	skipUnlinked
	skipBadgesDisabled
	skipTooLate
	skipNotOpen
	skipNothingLeft
	skipNoCampaign
)

// planSkip 是活动或游戏没有进入规划的原因，只带说明要用到的信息，相等就不必再说明一次
type planSkip struct {
	reason   skipReason
	campaign string
	linkURL  string
	opensAt  time.Time
	endsAt   time.Time
}

// compare 决定一个游戏有多个活动时说明哪个，结果不受活动列表顺序影响，否则原因没变也会重复说明
func (p planSkip) compare(other planSkip) int {
	return cmp.Or(
		cmp.Compare(p.reason, other.reason),
		p.opensAt.Compare(other.opensAt),
		p.endsAt.Compare(other.endsAt),
		cmp.Compare(p.campaign, other.campaign),
		cmp.Compare(p.linkURL, other.linkURL),
	)
}

// campaignSkip 判断活动能否进入规划，规划和说明都以它为准
func campaignSkip(campaign *domain.DropsCampaign, now time.Time, settings config.Settings) planSkip {
	opensAt, earnable := campaign.EarnableFrom(now)
	eligible := campaign.Eligible(settings.EnableBadgesEmotes)
	switch {
	case campaign.ExpiredAt(now):
		return planSkip{reason: skipNoCampaign}
	case !earnable:
		return planSkip{reason: skipNothingLeft}
	case settings.PriorityMode == config.SmartBalance && campaignCertainlyUnfinishable(campaign, now):
		return planSkip{reason: skipTooLate, campaign: campaign.Name}
	case !eligible && campaign.HasBadgeOrEmote():
		return planSkip{reason: skipBadgesDisabled, campaign: campaign.Name, endsAt: campaign.EndsAt}
	case !eligible:
		return planSkip{reason: skipUnlinked, campaign: campaign.Name, linkURL: campaign.LinkURL, endsAt: campaign.EndsAt}
	case !campaign.CanEarnWithin(now, now.Add(time.Hour), settings.EnableBadgesEmotes):
		return planSkip{reason: skipNotOpen, campaign: campaign.Name, opensAt: opensAt}
	default:
		return planSkip{reason: notSkipped}
	}
}

func priorityGameSkip(name string, campaigns []*domain.DropsCampaign, now time.Time, settings config.Settings) planSkip {
	if stringInList(name, settings.Exclude) {
		return planSkip{reason: skipExcluded}
	}

	selected := planSkip{reason: skipNoCampaign}
	for _, campaign := range campaigns {
		if !strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(campaign.Game.Name)) {
			continue
		}
		if skip := campaignSkip(campaign, now, settings); skip.compare(selected) < 0 {
			selected = skip
		}
	}
	return selected
}

// logSkippedPriorityGames 说明优先游戏为什么没有进入规划，和上次相同的不重复说明，只由主循环调用
func (s *Scheduler) logSkippedPriorityGames() {
	now := s.nowUTC()
	settings := s.settingsCopy()
	snapshot := s.snapshotCopy()

	skips := make(map[string]planSkip)
	for _, name := range settings.Priority {
		skips[name] = priorityGameSkip(name, snapshot.Inventory, now, settings)
		if skips[name] != s.explainedSkips[name] {
			logPlanSkip(s.logger.With("game", name), skips[name])
		}
	}
	s.explainedSkips = skips
}

func logPlanSkip(logger *slog.Logger, skip planSkip) {
	switch skip.reason {
	case skipUnlinked:
		if skip.linkURL != "" {
			logger = logger.With("link_url", skip.linkURL)
		}
		logger.Warn("scheduler.priority_game_skipped_unlinked", "campaign", skip.campaign, "ends_at", skip.endsAt)
	case skipBadgesDisabled:
		logger.Warn("scheduler.priority_game_skipped_badges_disabled", "campaign", skip.campaign, "ends_at", skip.endsAt)
	case skipExcluded:
		logger.Warn("scheduler.priority_game_skipped_excluded")
	case skipTooLate:
		logger.Info("scheduler.priority_game_skipped_too_late", "campaign", skip.campaign)
	case skipNotOpen:
		logger.Info("scheduler.priority_game_skipped_not_open", "campaign", skip.campaign, "starts_at", skip.opensAt)
	case skipNothingLeft:
		logger.Info("scheduler.priority_game_skipped_nothing_left")
	case skipNoCampaign:
		logger.Info("scheduler.priority_game_skipped_no_campaign")
	}
}
