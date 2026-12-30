package scheduler

import (
	"context"
	"strconv"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/i18n"
)

// twitchReportTimeout 是等推送的时长，看了这么久没有收到进度就去查询
const twitchReportTimeout = 2 * time.Minute

// watchMeter 累计当前频道的观看时长。按 settleRound 结算的心跳计，每次固定计一个间隔，
// 看时钟会把休眠和校时也算进去
type watchMeter struct {
	unreported time.Duration // Twitch 没有报告增长，满两分钟就查询并减一分钟，所以查不到增长时每分钟查一次
	reward     time.Duration // 奖励活动还没计入的零头
}

// settleRound 结算一次算在频道头上的心跳：给奖励活动计时，到时间就查询进度，没有进展满时限时处理停滞
func (s *Scheduler) settleRound(ctx context.Context, channel domain.Channel, played bool) {
	rewardDue, pollDue := s.addRound(&channel, played)
	if rewardDue && s.bookRewardMinute(&channel) {
		s.requestStep(StateInventoryFetch)
		return
	}
	if !pollDue {
		return
	}

	err := s.pollProgress(ctx, channel)
	if err != nil {
		s.logger.Warn("scheduler.current_drop_query_failed", "channel_id", channel.ID, "error", err)
	}
	if s.refreshWhenChannelExhausted(channel) {
		return
	}
	if err != nil && played {
		s.estimateMinute(&channel)
	}
	if s.settleStall(channel.ID, err == nil) {
		s.requestStep(StateInventoryFetch)
	}
}

// addRound 记一次心跳，返回奖励活动是否又看满一分钟，以及是否该查询进度
func (s *Scheduler) addRound(channel *domain.Channel, played bool) (rewardDue, pollDue bool) {
	now := s.nowUTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateRecordLocked(channel.ID, now, func(record *channelRecord) {
		record.idle += s.watchInterval
		record.playFailed = !played
	})
	if s.meter.unreported += s.watchInterval; s.meter.unreported >= twitchReportTimeout {
		s.meter.unreported -= time.Minute
		pollDue = true
	}
	if !played {
		return false, pollDue
	}

	if campaign := s.watchedCampaignLocked(now, channel); campaign == nil || !campaign.IsRewardCampaign {
		s.meter.reward = 0
	} else if s.meter.reward += s.watchInterval; s.meter.reward >= time.Minute {
		s.meter.reward -= time.Minute
		rewardDue = true
	}
	return rewardDue, pollDue
}

// 观看时长打满但认领事件迟到/丢失时, 频道上不再有可推进的活动。此时立即刷新 inventory
// 去认领掉宝并重算规划, 否则 watch 循环会一直向该频道空转到下次维护重载
func (s *Scheduler) refreshWhenChannelExhausted(channel domain.Channel) bool {
	now := s.nowUTC()
	s.mu.RLock()
	exhausted := s.watchedCampaignLocked(now, &channel) == nil
	s.mu.RUnlock()
	if !exhausted {
		return false
	}

	s.logger.Info("scheduler.channel_exhausted", watchingLogAttrs(channel)...)
	s.requestStep(StateInventoryFetch)
	return true
}

// pollProgress 查询并写入真实进度，没有会话也算查到
func (s *Scheduler) pollProgress(ctx context.Context, channel domain.Channel) error {
	dropID, currentMinutes, err := s.fetchCurrentDrop(ctx, channel.ID)
	if err != nil {
		return err
	}
	if !s.applyDropProgress(s.nowUTC(), &channel, dropID, currentMinutes) {
		return nil
	}

	attrs := []any{"drop_id", dropID, "current_minutes", currentMinutes}
	attrs = append(attrs, s.watchProgressAttrs(dropID)...)
	s.logger.Info("scheduler.drop_progress_polled", attrs...)
	return nil
}

// fetchCurrentDrop 查询正在计时的掉宝和分钟，没有会话时掉宝 ID 为空
func (s *Scheduler) fetchCurrentDrop(ctx context.Context, channelID int64) (string, int, error) {
	operation, err := gql.MustLookup(gql.OperationCurrentDrop).WithVariables(map[string]any{
		"channelID": strconv.FormatInt(channelID, 10),
	})
	if err != nil {
		return "", 0, i18n.Error("scheduler.current_drop_request_build_failed", "error", err)
	}

	// 查询会占用心跳循环或 PubSub 事件处理，超过一个心跳间隔就放弃
	ctx, cancel := context.WithTimeout(ctx, s.watchInterval)
	defer cancel()
	response, err := s.gqlClient.Do(ctx, operation)
	if gql.IsIncomplete(err, "currentUser.dropCurrentSession.dropID", "currentUser.dropCurrentSession.currentMinutesWatched") {
		return "", 0, err
	}

	data, err := asMap(response.Data, "data")
	if err != nil {
		return "", 0, err
	}
	currentUser := optionalMap(data["currentUser"])
	if len(currentUser) == 0 {
		return "", 0, nil
	}
	session := optionalMap(currentUser["dropCurrentSession"])
	if len(session) == 0 {
		return "", 0, nil
	}

	return stringValue(session, "dropID"), int(int64Value(session, "currentMinutesWatched")), nil
}
