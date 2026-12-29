package scheduler

import (
	"context"
	"fmt"
	"strings"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

func (s *Scheduler) claimReadyDrops(ctx context.Context, drops []*domain.TimedDrop) claimSweepResult {
	result := claimSweepResult{Total: len(drops)}
	for _, drop := range drops {
		claimed, err := s.claimDrop(ctx, drop)
		if err != nil {
			if ctx.Err() != nil {
				return result
			}
			s.logger.Warn("认领掉宝失败", "campaign_id", drop.Campaign.ID, "drop_id", drop.ID, "error", err)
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
		return claimOutcome{}, fmt.Errorf("构造 ClaimDrop 请求失败: %w", err)
	}

	response, err := s.gqlClient.Do(ctx, operation)
	if err != nil {
		return claimOutcome{}, err
	}

	data, err := asMap(response.Data, "data")
	if err != nil {
		return claimOutcome{}, err
	}
	rewards := optionalMap(data["claimDropRewards"])
	if rewards == nil && len(response.Errors) > 0 {
		return claimOutcome{}, fmt.Errorf("ClaimDrop 返回错误: %s", response.Errors[0].Message)
	}
	return parseClaimOutcome(rewards), nil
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
		s.logger.Warn("收到未知掉宝的认领事件", "drop_id", dropID, "claim_id", claimID)
		return nil
	}

	if drop.ClaimID != "" {
		if _, err := s.claimDrop(ctx, drop); err != nil {
			// 刷新时会再领一次。立即刷新多半还在故障期间，再失败就要等下次定时刷新
			s.requestStepAfter(StateInventoryFetch, s.errorRetryDelay)
			return fmt.Errorf("认领 websocket 掉宝失败: %w", err)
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
			s.logger.Warn("查询 CurrentDrop 失败，不再等待掉宝切换", "channel_id", channelID, "drop_id", claimedDropID, "error", err)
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
		return fmt.Errorf("构造 NotificationsDelete 请求失败: %w", err)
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
		return nil, fmt.Errorf("复制掉宝 %s 失败: %w", dropID, err)
	}
	return campaign.Drop(dropID), nil
}
