package auth

import (
	"context"
	"sync"

	"twitchdropsminergo/internal/i18n"
)

// contextMutex 是等待期间响应 ctx 的互斥锁，用于持锁期间会发网络请求的场合，零值可用
type contextMutex struct {
	initialize sync.Once
	held       chan struct{}
}

// Lock 在 ctx 结束时放弃等待并返回 ctx.Err()，此时未持有锁
func (m *contextMutex) Lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.initialize.Do(func() { m.held = make(chan struct{}, 1) })
	select {
	case m.held <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *contextMutex) Unlock() {
	select {
	case <-m.held:
	default:
		panic(i18n.T("auth.unlock_of_unlocked_mutex"))
	}
}
