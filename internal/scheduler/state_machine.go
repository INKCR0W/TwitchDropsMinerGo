package scheduler

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// pipeline 是调度步骤的执行顺序，一步成功后接着执行下一步
var pipeline = []State{
	StateInventoryFetch,
	StateGamesUpdate,
	StateChannelsCleanup,
	StateChannelsFetch,
	StateChannelSwitch,
}

// noStep 表示没有要执行的步骤
const noStep State = ""

func stepAfter(step State) State {
	index := slices.Index(pipeline, step)
	if index < 0 || index == len(pipeline)-1 {
		return noStep
	}
	return pipeline[index+1]
}

// pendingSteps 是还没做完的步骤和各自最早可执行的时刻，取系统时钟，与等待用的计时器一致
type pendingSteps map[State]time.Time

// next 返回现在该执行的步骤，没有时返回要等到的时刻，表空时两者都是零值。
// 退避中的步骤会挡住它前面的步骤，否则流水线会提前走到它
func (p pendingSteps) next(now time.Time) (step State, blockedUntil time.Time) {
	for _, candidate := range slices.Backward(pipeline) {
		readyAt, pending := p[candidate]
		if !pending {
			continue
		}
		if readyAt.After(now) {
			return step, readyAt
		}
		step = candidate
	}
	return step, time.Time{}
}

func (s *Scheduler) Run(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("scheduler 未初始化")
	}
	if ctx == nil {
		return fmt.Errorf("scheduler 运行上下文不能为空")
	}

	watchCtx, cancelWatch := context.WithCancel(ctx)
	s.wg.Add(1)
	go s.watchLoop(watchCtx)

	defer func() {
		s.enterStep(StateExit)
		cancelWatch()
		s.cancelMaintenance()
		s.signalWatch()
		s.wg.Wait()
		if err := s.pubsub.Stop(context.Background(), true); err != nil {
			s.logger.Warn("停止 PubSub 失败", "error", err)
		}
		if err := s.tracker.Close(context.Background()); err != nil {
			s.logger.Warn("关闭 watch 跟踪器失败", "error", err)
		}
	}()

	s.requestStep(StateInventoryFetch)
	return s.runPipeline(ctx, s.runStep)
}

// runPipeline 每次都走到流水线末尾才查待办表，否则频繁的刷新请求会让选频道一直执行不到
func (s *Scheduler) runPipeline(ctx context.Context, runStep func(context.Context, State) (State, error)) error {
	step := noStep
	for ctx.Err() == nil {
		if step == noStep {
			step = s.awaitStep(ctx)
			continue
		}

		s.enterStep(step)
		next, err := runStep(ctx, step)
		if err != nil {
			if !s.hasInventorySnapshot() {
				return err
			}
			s.retryLater(step, err)
			next = StateChannelSwitch
		}
		step = next
	}
	return nil
}

func (s *Scheduler) runStep(ctx context.Context, step State) (State, error) {
	switch step {
	case StateInventoryFetch:
		return s.handleInventoryFetch(ctx)
	case StateGamesUpdate:
		return s.handleGamesUpdate(ctx), nil
	case StateChannelsCleanup:
		return s.handleChannelsCleanup(), nil
	case StateChannelsFetch:
		return s.handleChannelsFetch(ctx)
	case StateChannelSwitch:
		return s.handleChannelSwitch(), nil
	case StateIdle:
		s.stopWatching(s.WatchingChannelID())
	}
	return noStep, nil
}

// awaitStep 等到有步骤可以执行，停机时返回 noStep
func (s *Scheduler) awaitStep(ctx context.Context) State {
	for {
		step, blockedUntil := s.nextPending()
		if step != noStep {
			return step
		}

		var unblocked <-chan time.Time
		if !blockedUntil.IsZero() {
			unblocked = time.After(time.Until(blockedUntil))
		}
		select {
		case <-ctx.Done():
			return noStep
		case <-s.stepRequested:
		case <-unblocked:
		}
	}
}

// nextPending 查待办表，表空说明失败过的步骤都已成功，此时才清除错误状态
func (s *Scheduler) nextPending() (State, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		s.lastRuntimeError = nil
		s.runtimeErrorSince = time.Time{}
	}
	return s.pending.next(time.Now())
}

// enterStep 是唯一写入调度状态的地方，只由主循环调用。只划掉这一步，后面的待办等走到时再划，中途失败才不会漏做
func (s *Scheduler) enterStep(step State) {
	s.mu.Lock()
	previous := s.state
	s.state = step
	delete(s.pending, step)
	s.mu.Unlock()

	if previous != step {
		s.logger.Info("调度状态切换", "from", previous, "to", step)
	}
}

// requestStep 请求主循环执行某一步，可在任意协程调用
func (s *Scheduler) requestStep(step State) {
	s.requestStepAfter(step, 0)
}

// requestStepAfter 请求主循环在 delay 之后执行某一步。已在待办表里的不动，退避不会因此提前结束
func (s *Scheduler) requestStepAfter(step State, delay time.Duration) {
	s.mu.Lock()
	if _, pending := s.pending[step]; !pending {
		s.pending[step] = time.Now().Add(delay)
	}
	s.mu.Unlock()

	select {
	case s.stepRequested <- struct{}{}:
	default:
	}
}

// retryLater 把失败的步骤放回待办表，执行期间又收到的同一请求也一起推迟
func (s *Scheduler) retryLater(step State, err error) {
	s.logger.Warn(
		"调度步骤失败，先用现有数据继续观看",
		"state", step,
		"error", err,
		"retry_delay", s.errorRetryDelay.String(),
	)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending[step] = time.Now().Add(s.errorRetryDelay)
	if s.lastRuntimeError == nil {
		s.runtimeErrorSince = s.nowUTC()
	}
	s.lastRuntimeError = err
}

func (s *Scheduler) hasInventorySnapshot() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.inventoryInitialized
}
