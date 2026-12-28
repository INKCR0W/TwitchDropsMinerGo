package scheduler

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestNextPendingStep(t *testing.T) {
	t.Parallel()
	now := testTime()
	soon, later := now.Add(10*time.Second), now.Add(40*time.Second)
	for name, test := range map[string]struct {
		pending     pendingSteps
		wantStep    State
		wantBlocked time.Time
	}{
		"没有待办":       {},
		"从最早的步骤开始":   {pending: pendingSteps{StateChannelsCleanup: now, StateChannelsFetch: now, StateChannelSwitch: now}, wantStep: StateChannelsCleanup},
		"恰好到期":       {pending: pendingSteps{StateChannelsFetch: now}, wantStep: StateChannelsFetch},
		"退避挡住前面的步骤":  {pending: pendingSteps{StateInventoryFetch: now, StateChannelsFetch: soon}, wantBlocked: soon},
		"退避不挡后面的步骤":  {pending: pendingSteps{StateInventoryFetch: soon, StateChannelsCleanup: now, StateChannelSwitch: now}, wantStep: StateChannelsCleanup},
		"都在退避时等后面的":  {pending: pendingSteps{StateInventoryFetch: soon, StateChannelsFetch: later}, wantBlocked: later},
		"后面的到期后一起执行": {pending: pendingSteps{StateInventoryFetch: now.Add(-time.Second), StateChannelsFetch: now}, wantStep: StateInventoryFetch},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			step, blockedUntil := test.pending.next(now)
			if step != test.wantStep || (step == noStep && !blockedUntil.Equal(test.wantBlocked)) {
				t.Fatalf("查表结果不匹配: step=%q want=%q blockedUntil=%v want=%v", step, test.wantStep, blockedUntil, test.wantBlocked)
			}
		})
	}
}

func TestPipelineCompletesRequestedAndFailedSteps(t *testing.T) {
	t.Parallel()
	for seed := range uint64(500) {
		synctest.Test(t, func(t *testing.T) { simulatePipeline(t, seed) })
		if t.Failed() {
			t.Fatalf("seed=%d", seed)
		}
	}
}

// simulatePipeline 用假步骤驱动真实的主循环，随机安排请求、耗时和失败，时刻用启动后经过的时长表示
func simulatePipeline(t *testing.T, seed uint64) {
	const stepLimit = 30 * time.Second
	random := rand.New(rand.NewPCG(seed, 0))
	// 精确到纳秒，避免事件同时发生
	randomBelow := func(limit time.Duration) time.Duration { return time.Duration(random.Int64N(int64(limit))) }

	scheduler := newTestScheduler(t, testSchedulerOptions{now: time.Now})
	scheduler.inventoryInitialized = true
	startedAt := time.Now()
	recoverAt := 5*time.Minute + randomBelow(10*time.Minute)

	failureRates := make(map[State]float64)
	for _, step := range pipeline[:len(pipeline)-1] {
		failureRates[step] = []float64{0, 0.3, 1}[random.IntN(3)]
	}
	requests := map[State][]time.Duration{StateInventoryFetch: {0}}
	scheduler.requestStep(StateInventoryFetch)
	for range random.IntN(40) {
		step, at := pipeline[random.IntN(len(pipeline))], randomBelow(recoverAt)
		requests[step] = append(requests[step], at)
		time.AfterFunc(at, func() { scheduler.requestStep(step) })
	}

	type stepRun struct {
		start, end time.Duration
		failed     bool
		next       State
	}
	var previous stepRun
	runs := make(map[State]stepRun)
	isUnfinished := func(step State) bool {
		run, ran := runs[step]
		return run.failed || slices.ContainsFunc(requests[step], func(at time.Duration) bool {
			return at <= time.Since(startedAt) && (!ran || at > run.start)
		})
	}

	runStep := func(_ context.Context, step State) (State, error) {
		run := stepRun{start: time.Since(startedAt), next: stepAfter(step)}
		if previous.next != noStep && (step != previous.next || run.start != previous.end) {
			t.Errorf("%s: 应接着执行 %s，实际执行 %s", previous.end, previous.next, step)
		}
		if last := runs[step]; last.failed && run.start-last.end < DefaultErrorRetryDelay {
			t.Errorf("%s: %s 绕过了退避，上次失败于 %s", run.start, step, last.end)
		}
		hasError := scheduler.StatusSnapshot().LastError != ""
		for _, other := range pipeline {
			scheduler.mu.RLock()
			_, pending := scheduler.pending[other]
			scheduler.mu.RUnlock()
			if other != step && isUnfinished(other) && !pending {
				t.Errorf("%s: 执行 %s 时 %s 还没做完，却不在待办表里", run.start, step, other)
			}
			if runs[other].failed && !hasError {
				t.Errorf("%s: %s 还没恢复，错误状态却已清除", run.start, other)
			}
		}

		time.Sleep(randomBelow(stepLimit >> random.IntN(8)))
		run.end = time.Since(startedAt)
		run.failed = run.start < recoverAt && random.Float64() < failureRates[step]
		if run.failed {
			run.next = StateChannelSwitch
		} else if (step == StateChannelsCleanup || step == StateChannelSwitch) && random.IntN(5) == 0 {
			run.next = StateIdle
		}
		previous, runs[step] = run, run
		if run.failed {
			return noStep, errOutage
		}
		return run.next, nil
	}

	settleBy := recoverAt + 2*DefaultErrorRetryDelay + time.Duration(2*len(pipeline))*stepLimit
	ctx, cancel := context.WithTimeout(t.Context(), settleBy)
	defer cancel()
	if err := scheduler.runPipeline(ctx, runStep); err != nil {
		t.Errorf("主循环返回错误: %v", err)
	}
	if status := scheduler.StatusSnapshot(); slices.ContainsFunc(pipeline, isUnfinished) || status.LastError != "" {
		t.Errorf("故障在 %s 结束，到 %s 仍没有恢复: LastError=%q runs=%v", recoverAt, settleBy, status.LastError, runs)
	}
}
