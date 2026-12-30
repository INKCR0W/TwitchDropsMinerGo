package scheduler

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/inventory"
)

type claimVerdict int

const (
	claimUnanswered claimVerdict = iota
	claimRejected
	claimWithheld
	claimGranted
)

type claimOutcome struct {
	verdict claimVerdict
	status  string
}

// unclaimedDrop 记录一个掉宝没领到的情况
type unclaimedDrop struct {
	answer       claimOutcome // 最近一次答复，请求出错时不变
	failingSince time.Time    // 从连续失败的第一次算起，未发放不算失败，会清零
	failure      string
}

func (d unclaimedDrop) failed(now time.Time, reason string) unclaimedDrop {
	if d.failingSince.IsZero() {
		d.failingSince = now
	}
	d.failure = reason
	return d
}

// parseClaimOutcome 解析领取结果，用得到的字段没查到时返回 queryErr
// 不看 isUserAccountConnected，徽章类掉宝领取成功时它也可能是 false
func parseClaimOutcome(response gql.Response, queryErr error) (claimOutcome, error) {
	if gql.IsIncomplete(queryErr, "claimDropRewards.status") {
		return claimOutcome{}, queryErr
	}
	data, err := asMap(response.Data, "data")
	if err != nil {
		return claimOutcome{}, err
	}

	rewards := optionalMap(data["claimDropRewards"])
	outcome := claimOutcome{verdict: claimRejected, status: stringValue(rewards, "status")}
	switch outcome.status {
	case "DROP_INSTANCE_ALREADY_CLAIMED":
		outcome.verdict = claimGranted
	case "ELIGIBLE_FOR_ALL":
		if gql.IsIncomplete(queryErr, "claimDropRewards.dropType.id") {
			return claimOutcome{}, queryErr
		}
		outcome.verdict = claimGranted
		if dropType, returned := rewards["dropType"]; returned && stringValue(optionalMap(dropType), "id") == "" {
			outcome.verdict = claimWithheld
		}
	}
	return outcome, nil
}

// recordClaimOutcome 更新快照和未领到的记录，返回未领到的原因是否与上次相同
func (s *Scheduler) recordClaimOutcome(drop *domain.TimedDrop, outcome claimOutcome) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if outcome.verdict == claimGranted {
		s.snapshot.Drops[drop.ID].MarkClaimed()
		delete(s.unclaimedDrops, drop.ID)
		return false
	}

	unclaimed := s.unclaimedDrops[drop.ID]
	repeated := unclaimed.answer == outcome
	if outcome.verdict == claimRejected {
		unclaimed = unclaimed.failed(s.nowUTC(), i18n.T("scheduler.claim_rejected_status", "status", strconv.Quote(outcome.status)))
	} else {
		unclaimed = unclaimedDrop{}
	}
	unclaimed.answer = outcome
	s.unclaimedDrops[drop.ID] = unclaimed
	return repeated
}

func (s *Scheduler) recordClaimError(dropID string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unclaimedDrops[dropID] = s.unclaimedDrops[dropID].failed(s.nowUTC(), err.Error())
}

// earliestClaimFailureLocked 只看现在仍可领取的掉宝，已在别处领取或过期的不会再重试
func (s *Scheduler) earliestClaimFailureLocked(now time.Time) ClaimFailure {
	var earliest ClaimFailure
	for _, dropID := range slices.Sorted(maps.Keys(s.unclaimedDrops)) {
		unclaimed, drop := s.unclaimedDrops[dropID], s.snapshot.Drops[dropID]
		if unclaimed.failingSince.IsZero() || drop == nil || !drop.CanClaim(now) {
			continue
		}
		if earliest.Since.IsZero() || unclaimed.failingSince.Before(earliest.Since) {
			earliest = ClaimFailure{Campaign: drop.Campaign.Name, Drop: drop.Name, Since: unclaimed.failingSince, Reason: unclaimed.failure}
		}
	}
	return earliest
}

// keepClaimsLocked 用已知的认领 ID 和领取结果补上新快照缺的，库存数据可能取自认领事件之前。
// 新快照带认领 ID，或只有它显示已领取时，以它为准；旧快照没有认领 ID 时不沿用，库存按奖励推断的已领取可能不准
func (s *Scheduler) keepClaimsLocked(snapshot inventory.Snapshot) {
	for dropID, previous := range s.snapshot.Drops {
		drop := snapshot.Drops[dropID]
		if drop == nil || drop.ClaimID != "" || previous.ClaimID == "" || (drop.IsClaimed && !previous.IsClaimed) {
			continue
		}
		drop.MarkClaimable(previous.ClaimID)
		drop.IsClaimed = previous.IsClaimed
	}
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
		logger.Info("scheduler.claim_succeeded")
	case claimWithheld:
		logger.Log(ctx, unclaimedLevel, "scheduler.claim_withheld", "link_url", campaign.LinkURL, "ends_at", campaign.EndsAt)
	case claimRejected:
		logger.Log(ctx, unclaimedLevel, "scheduler.claim_rejected", "status", outcome.status)
	}
}

func (s *Scheduler) pruneUnclaimedDropsLocked() {
	maps.DeleteFunc(s.unclaimedDrops, func(dropID string, _ unclaimedDrop) bool {
		return s.snapshot.Drops[dropID] == nil
	})
}
