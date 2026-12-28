package scheduler

import (
	"context"
	"errors"
	"time"

	"twitchdropsminergo/internal/domain"
)

var errWatchInterrupted = errors.New("watch 循环被中断")

const progressPushTimeout = 120 * time.Second

func (s *Scheduler) watch(channelID int64) {
	var (
		channel domain.Channel
		ok      bool
	)

	s.mu.Lock()
	changed := s.watchingChannelID != channelID
	s.watchingChannelID = channelID
	if changed {
		s.resetProgressAnnouncementsLocked()
		now := s.nowUTC()
		s.lastAdvanceAt = now
		s.lastProgressAt = now
		s.progressPushDeadline = now.Add(progressPushTimeout)
		s.lastProgressPollAt = time.Time{}
	}
	channel, ok = s.channels[channelID]
	s.mu.Unlock()

	if changed {
		if ok {
			s.logger.Info("切换观看频道", watchingLogAttrs(channel)...)
		} else {
			s.logger.Info("切换观看频道", "channel_id", channelID)
		}
		s.signalWatch()
	}
}

// stopWatching 停止观看 channelID，已经换到别的频道时不做任何事
func (s *Scheduler) stopWatching(channelID int64) {
	s.mu.Lock()
	if s.watchingChannelID != channelID {
		s.mu.Unlock()
		return
	}
	changed := channelID != 0 || !s.lastProgressAt.IsZero()
	channel, ok := s.channels[channelID]
	s.watchingChannelID = 0
	s.lastProgressAt = time.Time{}
	s.progressPushDeadline = time.Time{}
	s.lastProgressPollAt = time.Time{}
	s.lastAdvanceAt = time.Time{}
	s.mu.Unlock()

	if changed {
		if channelID != 0 {
			if ok {
				s.logger.Info("停止观看频道", watchingLogAttrs(channel)...)
			} else {
				s.logger.Info("停止观看频道", "channel_id", channelID)
			}
		}
		s.signalWatch()
	}
}

func (s *Scheduler) restartWatching() {
	s.signalWatch()
}

func (s *Scheduler) watchLoop(ctx context.Context) {
	defer s.wg.Done()

	for {
		channelID, ok := s.waitForWatchingChannel(ctx)
		if !ok {
			return
		}

		channel, exists := s.channel(channelID)
		if !exists || !channel.Online() {
			// 频道可能在被选中后、开始观看前下播，那时的变化事件不会触发换台
			s.stopWatching(channelID)
			s.requestStep(StateChannelSwitch)
			continue
		}

		sentAt := s.nowUTC()
		succeeded, err := s.tracker.SendWatch(ctx, channelID)
		watchReported := err == nil && succeeded
		if err != nil {
			s.logger.Warn("发送 watch 请求失败", "channel_id", channelID, "error", err)
		} else if !succeeded {
			s.logger.Warn("watch 请求未成功", "channel_id", channelID)
		}

		delay := max(s.progressDelay-s.nowUTC().Sub(sentAt), 0)
		if err := s.sleepWithWatchSignal(ctx, delay); err != nil {
			if errors.Is(err, errWatchInterrupted) {
				continue
			}
			return
		}

		// 已请求刷新时频道去留由新库存决定，不判定停滞
		if !s.resolveProgress(ctx, channel, watchReported) {
			s.checkWatchStall(channelID, watchReported)
		}

		elapsed := s.nowUTC().Sub(sentAt)
		if elapsed > s.watchInterval {
			elapsed = s.watchInterval
		}
		if err := s.sleepWithWatchSignal(ctx, s.watchInterval-elapsed); err != nil {
			if errors.Is(err, errWatchInterrupted) {
				continue
			}
			return
		}
	}
}

func (s *Scheduler) waitForWatchingChannel(ctx context.Context) (int64, bool) {
	for {
		s.mu.RLock()
		watchingChannelID := s.watchingChannelID
		s.mu.RUnlock()
		if watchingChannelID != 0 {
			return watchingChannelID, true
		}

		select {
		case <-ctx.Done():
			return 0, false
		case <-s.watchSignal:
		}
	}
}

func (s *Scheduler) sleepWithWatchSignal(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}

	timer := time.NewTimer(delay)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.watchSignal:
		return errWatchInterrupted
	case <-timer.C:
		return nil
	}
}

func (s *Scheduler) signalWatch() {
	select {
	case s.watchSignal <- struct{}{}:
	default:
	}
}
