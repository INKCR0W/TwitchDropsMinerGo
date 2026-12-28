package scheduler

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

// resolveProgress 返回是否已请求刷新 inventory
func (s *Scheduler) resolveProgress(ctx context.Context, channel domain.Channel, watchReported bool) bool {
	// 统一用进入本轮的时刻打进度戳, 否则 GQL 往返耗时会吃掉下一轮兜底的余量
	now := s.nowUTC()

	if s.beginProgressPoll(now) && s.syncProgressFromGQL(ctx, now, channel) {
		return s.refreshWhenChannelExhausted(now, channel)
	}

	if !watchReported || !s.shouldEstimateProgress(now) {
		return false
	}

	completedReward, reachedLimit, updated := s.bumpActiveCampaign(now, &channel)
	if !updated {
		return s.refreshWhenChannelExhausted(now, channel)
	}
	if completedReward {
		s.requestStep(StateInventoryFetch)
		return true
	}
	if reachedLimit {
		s.requestStep(StateChannelSwitch)
	}
	return false
}

// 观看时长打满但认领事件迟到/丢失时, 频道上不再有可推进的活动。此时立即刷新 inventory
// 去认领掉宝并重算规划, 否则 watch 循环会一直向该频道空转到下次维护重载
func (s *Scheduler) refreshWhenChannelExhausted(now time.Time, channel domain.Channel) bool {
	s.mu.RLock()
	exhausted := s.activeCampaignLocked(now, &channel) == nil &&
		s.pendingRewardCompletionCampaignLocked(now, &channel) == nil
	s.mu.RUnlock()
	if !exhausted {
		return false
	}

	s.logger.Info("当前频道已无可推进的活动，刷新 inventory", watchingLogAttrs(channel)...)
	s.requestStep(StateInventoryFetch)
	return true
}

func (s *Scheduler) syncProgressFromGQL(ctx context.Context, now time.Time, channel domain.Channel) bool {
	dropID, currentMinutes, ok, err := s.fetchCurrentDrop(ctx, channel.ID)
	if err != nil {
		s.logger.Warn("查询 CurrentDrop 失败，回退到本地估算", "channel_id", channel.ID, "error", err)
		return false
	}
	if !ok {
		return false
	}

	if !s.applyDropProgress(now, &channel, dropID, currentMinutes) {
		return false
	}

	attrs := []any{"drop_id", dropID, "current_minutes", currentMinutes}
	attrs = append(attrs, s.watchProgressAttrs(dropID)...)
	s.logger.Info("轮询到掉宝进度", attrs...)
	return true
}

func (s *Scheduler) fetchCurrentDrop(ctx context.Context, channelID int64) (string, int, bool, error) {
	operation, err := gql.MustLookup(gql.OperationCurrentDrop).WithVariables(map[string]any{
		"channelID": strconv.FormatInt(channelID, 10),
	})
	if err != nil {
		return "", 0, false, fmt.Errorf("构造 CurrentDrop 请求失败: %w", err)
	}

	// 查询会占用心跳循环或 PubSub 事件处理，超过一个心跳间隔就放弃
	ctx, cancel := context.WithTimeout(ctx, s.watchInterval)
	defer cancel()
	response, err := s.gqlClient.Do(ctx, operation)
	if err != nil {
		return "", 0, false, err
	}

	data, err := asMap(response.Data, "data")
	if err != nil {
		return "", 0, false, err
	}
	currentUser := optionalMap(data["currentUser"])
	if len(currentUser) == 0 {
		return "", 0, false, nil
	}
	session := optionalMap(currentUser["dropCurrentSession"])
	if len(session) == 0 {
		return "", 0, false, nil
	}

	dropID := stringValue(session, "dropID")
	if dropID == "" {
		return "", 0, false, nil
	}

	return dropID, int(int64Value(session, "currentMinutesWatched")), true, nil
}

// 推送超时或即将判定频道卡住时查询进度，查询失败同样遵守一分钟间隔
func (s *Scheduler) beginProgressPoll(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	stallTimeout := time.Duration(s.settings.WatchStallMinutes) * time.Minute
	stallDue := stallTimeout > 0 && !s.lastAdvanceAt.IsZero() && now.Sub(s.lastAdvanceAt) >= stallTimeout
	if !stallDue && now.Before(s.progressPushDeadline) {
		return false
	}
	if !s.lastProgressPollAt.IsZero() && now.Sub(s.lastProgressPollAt) < time.Minute {
		return false
	}
	s.lastProgressPollAt = now
	return true
}

// 本地补分钟独立于推送等待和轮询间隔
func (s *Scheduler) shouldEstimateProgress(now time.Time) bool {
	if s == nil {
		return false
	}

	s.mu.RLock()
	lastProgressAt := s.lastProgressAt
	s.mu.RUnlock()

	return lastProgressAt.IsZero() || now.Sub(lastProgressAt) >= time.Minute
}
