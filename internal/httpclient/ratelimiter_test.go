package httpclient

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestWindowLimiterBlocksAfterCapacity(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		limiter, err := NewWindowLimiter(2, 100*time.Millisecond)
		if err != nil {
			t.Fatalf("NewWindowLimiter 返回错误: %v", err)
		}

		start := time.Now()
		for i, want := range []time.Duration{0, 0, 100 * time.Millisecond} {
			if err := limiter.Wait(t.Context()); err != nil {
				t.Fatalf("第 %d 次 Wait 返回错误: %v", i+1, err)
			}
			if elapsed := time.Since(start); elapsed != want {
				t.Fatalf("第 %d 次 Wait 应在 %v 时返回，实际为 %v", i+1, want, elapsed)
			}
		}
	})
}

func TestWindowLimiterHonorsContextCancel(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		limiter, err := NewWindowLimiter(1, time.Second)
		if err != nil {
			t.Fatalf("NewWindowLimiter 返回错误: %v", err)
		}
		if err := limiter.Wait(t.Context()); err != nil {
			t.Fatalf("预热 Wait 返回错误: %v", err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		start := time.Now()
		if err := limiter.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("期望返回 context.DeadlineExceeded，实际为 %v", err)
		}
		if elapsed := time.Since(start); elapsed != 50*time.Millisecond {
			t.Fatalf("应在 ctx 到期时返回，实际等了 %v", elapsed)
		}
	})
}
