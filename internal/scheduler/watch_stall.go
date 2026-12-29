package scheduler

import (
	"time"

	"twitchdropsminergo/internal/domain"
)

const (
	// 首次回避的时长是停滞时限的几倍，再试一次要花一个时限
	stallCooldownTrials = 3
	maxStallCooldown    = 4 * time.Hour
)

// channelStall 记录频道连续停滞的情况，有进展就删除
type channelStall struct {
	at      time.Time // 最近一次停滞
	count   int
	refused bool // 最近一次停滞时拒绝播放，没有拒绝时奖励活动仍能挂
}

// on 返回停滞对活动的影响，不影响时为零值
func (c channelStall) on(campaign *domain.DropsCampaign) channelStall {
	if campaign.IsRewardCampaign && !c.refused {
		return channelStall{}
	}
	return c
}

// cooldown 是回避时长，连续停滞时逐次加倍
func (c channelStall) cooldown(timeout time.Duration) time.Duration {
	cooldown := min(stallCooldownTrials*timeout, maxStallCooldown)
	for range c.count - 1 {
		cooldown = min(2*cooldown, maxStallCooldown)
	}
	return cooldown
}

// avoidedUntilLocked 返回停滞原定回避到什么时候，不再回避时为零值。
// 到期后还要距最近一次再试失败满一个首次回避时长，否则坏频道多时逐个再试会占满时间。
// 首次停滞不算在内，否则别的游戏逐个试新频道时会一直推后优先的游戏
func (s *Scheduler) avoidedUntilLocked(stall channelStall, now time.Time) time.Time {
	if stall.count == 0 {
		return time.Time{}
	}
	timeout := s.stallTimeoutLocked()
	until := stall.at.Add(stall.cooldown(timeout))
	if now.Before(until) {
		return until
	}
	for _, other := range s.stalls {
		if other.count > 1 && now.Before(other.at.Add(channelStall{}.cooldown(timeout))) {
			return until
		}
	}
	return time.Time{}
}

func (s *Scheduler) stallTimeoutLocked() time.Duration {
	return time.Duration(s.settings.WatchStallMinutes) * time.Minute
}

func (s *Scheduler) stallDueLocked() bool {
	timeout := s.stallTimeoutLocked()
	return timeout > 0 && s.meter.idle >= timeout
}

// judgeStallLocked 在没有进展满时限时判定频道停滞。只在进度查询或库存刷新成功、带回的进展计入之后调用，没查到时不能下结论
func (s *Scheduler) judgeStallLocked(channelID int64, now time.Time) {
	if !s.stallDueLocked() {
		return
	}
	s.meter.idle = 0
	stall := channelStall{at: now, count: s.stalls[channelID].count + 1, refused: s.meter.refused}
	s.stalls[channelID] = stall
	timeout := s.stallTimeoutLocked()
	s.logger.Info(
		"频道长时间无进度",
		"channel_id", channelID,
		"stall_minutes", int(timeout.Minutes()),
		"stall_count", stall.count,
		"avoided_until", now.Add(stall.cooldown(timeout)),
	)
}

// settleStall 在查询进度后处理停滞，返回要不要刷新库存。查询失败时靠刷新来判定，查到没动时刷新会认领看满但没收到推送的掉宝
func (s *Scheduler) settleStall(channelID int64, answered bool) bool {
	now := s.nowUTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	due := s.stallDueLocked()
	if answered {
		s.judgeStallLocked(channelID, now)
	}
	return due
}

// recordAdvanceLocked 记录在频道上看出了活动的真实进展，频道的停滞记录影响这个活动时已被推翻，删掉
func (s *Scheduler) recordAdvanceLocked(campaign *domain.DropsCampaign, channelID int64, now time.Time) {
	s.lastProgressAt = now
	s.meter.idle = 0
	if !campaign.IsRewardCampaign {
		s.meter.unreported = 0
	}
	if s.stalls[channelID].on(campaign).count > 0 {
		delete(s.stalls, channelID)
	}
}
