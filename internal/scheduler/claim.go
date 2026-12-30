package scheduler

import (
	"context"
	"strings"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/i18n"
)

func (s *Scheduler) claimReadyDrops(ctx context.Context, drops []*domain.TimedDrop) claimSweepResult {
	result := claimSweepResult{Total: len(drops)}
	for _, drop := range drops {
		claimed, err := s.claimDrop(ctx, drop)
		if err != nil {
			if ctx.Err() != nil {
				return result
			}
			s.logger.Warn("scheduler.claim_failed", "campaign_id", drop.Campaign.ID, "drop_id", drop.ID, "error", err)
		}
		if claimed {
			result.Claimed++
		} else {
			result.Failed++
		}
	}

	return result
}

// claimDrop 接收快照副本中的掉宝，结果按 ID 写回当前快照
func (s *Scheduler) claimDrop(ctx context.Context, drop *domain.TimedDrop) (bool, error) {
	requestCtx, cancel := context.WithTimeout(ctx, s.mutationTimeout)
	defer cancel()

	outcome, err := s.requestDropClaim(requestCtx, drop.ClaimID)
	if err != nil {
		if ctx.Err() == nil {
			s.recordClaimError(drop.ID, err)
		}
		return false, err
	}

	repeated := s.recordClaimOutcome(drop, outcome)
	s.logClaimOutcome(ctx, drop, outcome, repeated)
	return outcome.verdict == claimGranted, nil
}

func (s *Scheduler) requestDropClaim(ctx context.Context, claimID string) (claimOutcome, error) {
	operation, err := gql.MustLookup(gql.OperationClaimDrop).WithVariables(map[string]any{
		"input": map[string]any{
			"dropInstanceID": claimID,
		},
	})
	if err != nil {
		return claimOutcome{}, i18n.Error("scheduler.claim_request_build_failed", "error", err)
	}

	response, err := s.gqlClient.Do(ctx, operation)
	return parseClaimOutcome(response, err)
}

func (s *Scheduler) processDropClaim(ctx context.Context, message dropEventMessage) error {
	dropID := strings.TrimSpace(message.Data.DropID)
	claimID := strings.TrimSpace(message.Data.DropInstanceID)
	if dropID == "" {
		return nil
	}

	drop, err := s.updateDropClaim(dropID, claimID)
	if err != nil {
		return err
	}
	if drop == nil {
		s.logger.Warn("scheduler.unknown_drop_claim", "drop_id", dropID, "claim_id", claimID)
		return nil
	}

	if drop.ClaimID != "" {
		if _, err := s.claimDrop(ctx, drop); err != nil {
			// 刷新时会再领一次。立即刷新多半还在故障期间，再失败就要等下次定时刷新
			s.requestStepAfter(StateInventoryFetch, s.errorRetryDelay)
			return i18n.Error("scheduler.pushed_claim_failed", "error", err)
		}
	}

	if watching := s.currentWatchingChannel(); watching != nil {
		if err := s.awaitDropSwitch(ctx, watching.ID, dropID); err != nil {
			return err
		}
	}

	// 等待期间可能已经停看或换台
	if watching := s.currentWatchingChannel(); watching != nil && s.campaignCanEarn(drop.Campaign.ID, watching) {
		s.restartWatching()
		return nil
	}
	s.requestStep(StateInventoryFetch)
	return nil
}

// awaitDropSwitch 等待 Twitch 切换到下一个掉宝，查询失败就不再等待，只有 ctx 结束时返回错误
func (s *Scheduler) awaitDropSwitch(ctx context.Context, channelID int64, claimedDropID string) error {
	if err := s.sleep(ctx, 4*time.Second); err != nil {
		return err
	}
	for range 8 {
		currentDropID, _, err := s.fetchCurrentDrop(ctx, channelID)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			s.logger.Warn("scheduler.drop_switch_wait_aborted", "channel_id", channelID, "drop_id", claimedDropID, "error", err)
			return nil
		}
		if currentDropID != claimedDropID {
			return nil
		}
		if err := s.sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scheduler) deleteNotification(ctx context.Context, notificationID string) error {
	operation, err := gql.MustLookup(gql.OperationNotificationsDelete).WithVariables(map[string]any{
		"input": map[string]any{
			"id": notificationID,
		},
	})
	if err != nil {
		return i18n.Error("scheduler.notification_request_build_failed", "error", err)
	}

	ctx, cancel := context.WithTimeout(ctx, s.mutationTimeout)
	defer cancel()
	if _, err := s.gqlClient.Do(ctx, operation); err != nil {
		return err
	}
	return nil
}

func (s *Scheduler) readyDrops(now time.Time) []*domain.TimedDrop {
	snapshot := s.snapshotCopy()
	ready := make([]*domain.TimedDrop, 0)
	for _, campaign := range snapshot.Inventory {
		if campaign == nil || campaign.UpcomingAt(now) {
			continue
		}
		for _, drop := range campaign.Drops() {
			if drop.CanClaim(now) {
				ready = append(ready, drop)
			}
		}
	}
	return ready
}

// updateDropClaim 写入新的认领 ID 并返回掉宝的副本，掉宝未知时返回 nil
func (s *Scheduler) updateDropClaim(dropID string, claimID string) (*domain.TimedDrop, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	drop := s.snapshot.Drops[dropID]
	if drop == nil {
		return nil, nil
	}
	if claimID != "" {
		drop.MarkClaimable(claimID)
	}

	campaign, err := cloneCampaign(drop.Campaign)
	if err != nil {
		return nil, i18n.Error("scheduler.drop_copy_failed", "drop_id", dropID, "error", err)
	}
	return campaign.Drop(dropID), nil
}
