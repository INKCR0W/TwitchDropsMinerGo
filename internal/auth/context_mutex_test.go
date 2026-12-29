package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestContextMutexAllowsOneHolder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const holders = 10
		var (
			mutex contextMutex
			group sync.WaitGroup
			held  bool
		)
		startedAt := time.Now()
		for range holders {
			group.Go(func() {
				if err := mutex.Lock(t.Context()); err != nil {
					t.Errorf("Lock 返回错误: %v", err)
					return
				}
				defer mutex.Unlock()
				if held {
					t.Error("锁被同时持有")
				}
				held = true
				time.Sleep(time.Second)
				held = false
			})
		}
		group.Wait()
		if elapsed := time.Since(startedAt); elapsed != holders*time.Second {
			t.Fatalf("持锁区间应依次执行，总耗时 %s", elapsed)
		}
	})
}

func TestContextMutexWaiterLeavesWhenContextEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mutex contextMutex
		if err := mutex.Lock(t.Context()); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		startedAt := time.Now()
		if err := mutex.Lock(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(startedAt) != time.Second {
			t.Fatalf("应在 ctx 到期时放弃等待: err=%v elapsed=%s", err, time.Since(startedAt))
		}

		mutex.Unlock()
		if err := mutex.Lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ctx 已结束时不应获得锁: %v", err)
		}
		if err := mutex.Lock(t.Context()); err != nil {
			t.Fatalf("放弃等待后锁应仍可使用: %v", err)
		}
		mutex.Unlock()
	})
}
