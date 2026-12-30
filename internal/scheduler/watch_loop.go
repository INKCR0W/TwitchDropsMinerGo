package scheduler

import (
	"context"
	"errors"
	"time"

	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/watch"
)

var errWatchInterrupted = i18n.Error("scheduler.watch_interrupted")

func (s *Scheduler) watch(channelID int64) {
	s.mu.Lock()
	changed := s.watchingChannelID != channelID
	s.watchingChannelID = channelID
	if changed {
		s.resetProgressAnnouncementsLocked()
		s.meter = watchMeter{}
	}
	if s.watchingSince.IsZero() {
		s.watchingSince = s.nowUTC()
	}
	s.mu.Unlock()

	if changed {
		if channel, ok := s.tracker.Channel(channelID); ok {
			s.logger.Info("scheduler.watching_channel_changed", watchingLogAttrs(channel)...)
		} else {
			s.logger.Info("scheduler.watching_channel_changed", "channel_id", channelID)
		}
		s.signalWatch()
	}
}

// stopWatching 停止观看 channelID，已经换到别的频道时不做任何事
func (s *Scheduler) stopWatching(channelID int64) {
	s.mu.Lock()
	if channelID == 0 || s.watchingChannelID != channelID {
		s.mu.Unlock()
		return
	}
	s.watchingChannelID = 0
	s.mu.Unlock()

	if channel, ok := s.tracker.Channel(channelID); ok {
		s.logger.Info("scheduler.watching_stopped", watchingLogAttrs(channel)...)
	} else {
		s.logger.Info("scheduler.watching_stopped", "channel_id", channelID)
	}
	s.signalWatch()
}

// idle 在没有频道可看时结束这一段观看
func (s *Scheduler) idle() {
	s.stopWatching(s.WatchingChannelID())
	s.mu.Lock()
	s.watchingSince = time.Time{}
	// 没有频道可看可能只是因为库存没查全，这时算出错，不能安静地等到定时刷新
	startedUnknown := s.snapshot.StartedUnknown
	if startedUnknown && s.lastRuntimeError == nil {
		s.lastRuntimeError = i18n.Error("scheduler.inventory_incomplete")
		s.runtimeErrorSince = s.nowUTC()
	}
	s.mu.Unlock()

	if startedUnknown {
		s.requestStepAfter(StateInventoryFetch, s.errorRetryDelay)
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

		channel, exists := s.tracker.Channel(channelID)
		if !exists || !channel.Online() {
			// 频道可能在被选中后、开始观看前下播，那时的变化事件不会触发换台
			s.stopWatching(channelID)
			s.requestStep(StateChannelSwitch)
			continue
		}

		sentAt := s.nowUTC()
		played, watchErr := s.tracker.SendWatch(ctx, channelID)
		if watchErr != nil {
			s.logger.Warn("scheduler.watch_request_failed", "channel_id", channelID, "error", watchErr)
		} else if !played {
			s.logger.Warn("scheduler.watch_request_unsuccessful", "channel_id", channelID)
		}

		delay := max(s.progressDelay-s.nowUTC().Sub(sentAt), 0)
		if err := s.sleepWithWatchSignal(ctx, delay); err != nil {
			if errors.Is(err, errWatchInterrupted) {
				continue
			}
			return
		}

		// 曾经停滞的频道播放失败一律计时，否则再试没有结论，别的频道一直轮不到。从没停滞的只计明确拒绝，其他失败可能是断网或 Twitch 故障
		if played || errors.Is(watchErr, watch.ErrPlaybackRefused) || s.hasStalled(channelID) {
			s.settleRound(ctx, channel, played)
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
		case <-s.watchSignal:
			return errWatchInterrupted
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
