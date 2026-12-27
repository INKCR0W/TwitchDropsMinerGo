package scheduler

import (
	"context"
	"log/slog"
	"maps"

	"twitchdropsminergo/internal/domain"
)

type claimVerdict int

const (
	claimRejected claimVerdict = iota
	claimWithheld
	claimGranted
)

type claimOutcome struct {
	verdict claimVerdict
	status  string
}

// parseClaimOutcome 不看 isUserAccountConnected，徽章类掉宝领取成功时它也可能是 false
func parseClaimOutcome(rewards map[string]any) claimOutcome {
	outcome := claimOutcome{status: stringValue(rewards, "status")}
	switch outcome.status {
	case "DROP_INSTANCE_ALREADY_CLAIMED":
		outcome.verdict = claimGranted
	case "ELIGIBLE_FOR_ALL":
		outcome.verdict = claimGranted
		if dropType, returned := rewards["dropType"]; returned && stringValue(optionalMap(dropType), "id") == "" {
			outcome.verdict = claimWithheld
		}
	}
	return outcome
}

// recordClaimOutcome 更新快照和未领到的记录，返回未领到的原因是否与上次相同
func (s *Scheduler) recordClaimOutcome(drop *domain.TimedDrop, outcome claimOutcome) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if outcome.verdict == claimGranted {
		s.snapshot.Drops[drop.ID].MarkClaimed()
		delete(s.unclaimedOutcomes, drop.ID)
		return false
	}

	previous, recorded := s.unclaimedOutcomes[drop.ID]
	s.unclaimedOutcomes[drop.ID] = outcome
	return recorded && previous == outcome
}

func (s *Scheduler) logClaimOutcome(ctx context.Context, drop *domain.TimedDrop, outcome claimOutcome, repeated bool) {
	campaign := drop.Campaign
	logger := s.logger.With("campaign_id", campaign.ID, "campaign", campaign.Name, "drop_id", drop.ID, "drop", drop.Name)
	unclaimedLevel := slog.LevelWarn
	if repeated {
		unclaimedLevel = slog.LevelDebug
	}

	switch outcome.verdict {
	case claimGranted:
		logger.Info("认领掉宝成功")
	case claimWithheld:
		logger.Log(ctx, unclaimedLevel, "Twitch 未发放掉宝，关联或重新关联游戏账号后会自动重试领取", "link_url", campaign.LinkURL, "ends_at", campaign.EndsAt)
	case claimRejected:
		logger.Log(ctx, unclaimedLevel, "Twitch 拒绝认领掉宝", "status", outcome.status)
	}
}

func (s *Scheduler) pruneUnclaimedOutcomesLocked() {
	maps.DeleteFunc(s.unclaimedOutcomes, func(dropID string, _ claimOutcome) bool {
		return s.snapshot.Drops[dropID] == nil
	})
}
