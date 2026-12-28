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
		logger.Warn("优先游戏没有挂：Twitch 显示还没关联游戏账号，请在 Twitch 的掉宝活动页关联，关联后会自动挂", "campaign", skip.campaign, "ends_at", skip.endsAt)
	case skipBadgesDisabled:
		logger.Warn("优先游戏没有挂：活动含徽章或表情奖励，要挂请在 settings.json 把 enable_badges_emotes 改为 true 并重启", "campaign", skip.campaign, "ends_at", skip.endsAt)
	case skipExcluded:
		logger.Warn("优先游戏没有挂：它同时在 exclude 里，要挂请在 settings.json 把它从 exclude 删掉并重启")
	case skipTooLate:
		logger.Info("优先游戏没有挂：剩余时间不够挂完任何掉宝，smart_balance 模式会跳过", "campaign", skip.campaign)
	case skipNotOpen:
		logger.Info("优先游戏没有挂：掉宝还没开放，到时会自动挂", "campaign", skip.campaign, "starts_at", skip.opensAt)
	case skipNothingLeft:
		logger.Info("优先游戏没有挂：现有活动里没有还能靠观看获得的掉宝，已挂完、等待领取、已截止或需要订阅")
	case skipNoCampaign:
		logger.Info("优先游戏没有挂：现在没有查到可挂的活动，如果 Twitch 上有，请核对 priority 里的游戏名")
	}
}
