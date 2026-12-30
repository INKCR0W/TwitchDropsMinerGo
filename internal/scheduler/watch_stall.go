package scheduler

import (
	"maps"
	"time"

	"twitchdropsminergo/internal/domain"
)

const (
	// 回避的时长是停滞时限的几倍，再试一次要花一个时限
	stallCooldownTrials = 3

	channelRecordRetention = 7 * 24 * time.Hour
)

// channelRecord 是频道最近的表现，换台或频道移除后仍保留，再看时接着用
type channelRecord struct {
	watchedAt    time.Time     // 最近一次看它，太久没看的清掉
	progressedAt time.Time     // 最近一次进展，停滞期间不受影响的活动有进展不算
	idle         time.Duration // 看着它没有任何进展的时长，按 settleRound 结算的心跳计。换台不清，否则每次没满时限就被打断的频道一直判不了
	playFailed   bool          // 最近一次心跳播放失败
	stall        channelStall
	everStalled  bool // 曾经停滞，有进展也不清，进展可能是换台前在别的频道挂的，恢复了也可能再坏
}

// channelStall 记录频道最近一次停滞，受影响的活动有进展就清零
type channelStall struct {
	at         time.Time
	repeated   bool // 上次停滞后没有进展又停滞，也就是再试失败
	playFailed bool // 停滞时播放失败，能播放时奖励活动仍能挂
}

// active 表示停滞后还没有恢复
func (c channelStall) active() bool {
	return !c.at.IsZero()
}

// on 返回停滞对活动的影响，不影响时为零值
func (c channelStall) on(campaign *domain.DropsCampaign) channelStall {
	if campaign.IsRewardCampaign && !c.playFailed {
		return channelStall{}
	}
	return c
}

// avoidedUntilLocked 返回停滞原定回避到什么时候，不再回避时为零值。
// 到期后还要距最近一次再试失败满一个回避时长，否则坏频道多时逐个再试会占满时间。
// 首次停滞不算在内，否则别的游戏逐个试新频道时会一直推后优先的游戏
func (s *Scheduler) avoidedUntilLocked(stall channelStall, now time.Time) time.Time {
	cooldown := s.stallCooldownLocked()
	until := stall.at.Add(cooldown)
	if now.Before(until) {
		return until
	}
	for _, other := range s.records {
		if other.stall.repeated && now.Before(other.stall.at.Add(cooldown)) {
			return until
		}
	}
	return time.Time{}
}

// updateRecordLocked 修改正在看的频道的记录
func (s *Scheduler) updateRecordLocked(channelID int64, now time.Time, update func(*channelRecord)) {
	record := s.records[channelID]
	record.watchedAt = now
	update(&record)
	s.records[channelID] = record
}

func (s *Scheduler) hasStalled(channelID int64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.records[channelID].everStalled
}

func (s *Scheduler) stallCooldownLocked() time.Duration {
	return stallCooldownTrials * s.stallTimeoutLocked()
}

func (s *Scheduler) stallTimeoutLocked() time.Duration {
	return time.Duration(s.settings.WatchStallMinutes) * time.Minute
}

func (s *Scheduler) stallDueLocked(channelID int64) bool {
	timeout := s.stallTimeoutLocked()
	return timeout > 0 && s.records[channelID].idle >= timeout
}

// judgeStallLocked 在没有进展满时限时判定频道停滞。只在进度查询或库存刷新成功、带回的进展计入之后调用，没查到时不能下结论
func (s *Scheduler) judgeStallLocked(channelID int64, now time.Time) {
	if !s.stallDueLocked(channelID) {
		return
	}
	repeated := s.records[channelID].stall.active()
	s.updateRecordLocked(channelID, now, func(record *channelRecord) {
		record.idle, record.everStalled = 0, true
		record.stall = channelStall{at: now, repeated: repeated, playFailed: record.playFailed}
	})
	s.logger.Info(
		"scheduler.channel_stalled",
		"channel_id", channelID,
		"stall_minutes", int(s.stallTimeoutLocked().Minutes()),
		"repeated", repeated,
		"avoided_until", now.Add(s.stallCooldownLocked()),
	)
}

// settleStall 在查询进度后处理停滞，返回要不要刷新库存。查询失败时靠刷新来判定，查到没动时刷新会认领看满但没收到推送的掉宝
func (s *Scheduler) settleStall(channelID int64, answered bool) bool {
	now := s.nowUTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	due := s.stallDueLocked(channelID)
	if answered {
		s.judgeStallLocked(channelID, now)
	}
	return due
}

// recordAdvanceLocked 记录在频道上看出了活动的真实进展。频道的停滞不影响这个活动时，进展不能说明频道恢复了，停滞不清
func (s *Scheduler) recordAdvanceLocked(campaign *domain.DropsCampaign, channelID int64, now time.Time) {
	s.lastProgressAt = now
	if !campaign.IsRewardCampaign {
		s.meter.unreported = 0
	}
	s.updateRecordLocked(channelID, now, func(record *channelRecord) {
		record.idle = 0
		if !record.stall.active() || record.stall.on(campaign).active() {
			record.progressedAt, record.stall = now, channelStall{}
		}
	})
}

func (s *Scheduler) pruneChannelRecordsLocked(now time.Time) {
	expiredAt := now.Add(-channelRecordRetention)
	maps.DeleteFunc(s.records, func(_ int64, record channelRecord) bool {
		return record.watchedAt.Before(expiredAt)
	})
}
