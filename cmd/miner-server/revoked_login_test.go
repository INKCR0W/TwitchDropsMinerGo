package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/gql"
)

type unlimited struct{}

func (unlimited) Wait(context.Context) error { return nil }

// newRunningService 返回已登录的认证状态，以及接到它的 GQL 客户端
// reply 决定假 GQL 服务器返回的状态码，可能被并发调用
func newRunningService(t *testing.T, reply func() int) (*authFixture, *gql.Client) {
	t.Helper()
	f := newAuthFixture(t)
	if err := f.state.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("读取 GQL 请求失败: %v", err)
		}
		status := reply()
		w.WriteHeader(status)
		switch {
		case status != http.StatusOK:
			_, _ = io.WriteString(w, `{"error":"Unauthorized","status":401,"message":"The \"Authorization\" token is invalid."}`)
		case bytes.HasPrefix(body, []byte("[")):
			_, _ = io.WriteString(w, `[{"data":{}}]`)
		default:
			_, _ = io.WriteString(w, `{"data":{}}`)
		}
	}))
	t.Cleanup(server.Close)
	client, err := gql.NewClient(gql.ClientOptions{
		HTTPClient:      f.client,
		HeadersProvider: f.state.HeadersProvider(auth.HeadersOptions{GQL: true}),
		OnUnauthorized:  f.state.Invalidate,
		Endpoint:        server.URL,
		Limiter:         unlimited{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, client
}

func queryInventory(ctx context.Context, client *gql.Client) error {
	_, err := client.Do(ctx, gql.MustLookup(gql.OperationInventory))
	return err
}

var gqlRequests = map[string]func(context.Context, *gql.Client) error{
	"单个请求": queryInventory,
	"批量请求": func(ctx context.Context, client *gql.Client) error {
		_, err := client.DoBatch(ctx, []gql.Operation{gql.MustLookup(gql.OperationInventory)})
		return err
	},
}

func TestRevokedTokenRequiresLoginOnFirstRejectedRequest(t *testing.T) {
	for name, request := range gqlRequests {
		t.Run(name, func(t *testing.T) {
			f, client := newRunningService(t, func() int { return http.StatusUnauthorized })
			f.validateStatus.Store(http.StatusUnauthorized)
			if err := request(t.Context(), client); !errors.Is(err, auth.ErrLoginRequired) {
				t.Fatalf("应立即提示需要登录，实际为 %v", err)
			}
			if f.state.Snapshot().UserID != 0 {
				t.Fatal("登录失效后仍显示已登录")
			}
		})
	}
}

func TestRejectedRequestKeepsLoginWhenRevalidationIsUnavailable(t *testing.T) {
	var rejected atomic.Bool
	rejected.Store(true)
	f, client := newRunningService(t, func() int {
		if rejected.Load() {
			return http.StatusUnauthorized
		}
		return http.StatusOK
	})
	f.validateStatus.Store(http.StatusServiceUnavailable)
	if err := queryInventory(t.Context(), client); err == nil || errors.Is(err, auth.ErrLoginRequired) || !strings.Contains(err.Error(), "token validate") {
		t.Fatalf("应返回复核失败而不是需要登录，实际为 %v", err)
	}
	if snapshot := f.state.Snapshot(); snapshot.UserID != 7 || snapshot.AccessToken != "token" {
		t.Fatal("复核端点暂时出错时不应丢弃当前登录")
	}

	rejected.Store(false)
	f.validateStatus.Store(http.StatusOK)
	if err := queryInventory(t.Context(), client); err != nil {
		t.Fatalf("复核端点恢复后应继续使用原登录: %v", err)
	}
}

func TestConcurrentRejectionsRevalidateAtMostOncePerRequest(t *testing.T) {
	const concurrency = 8
	var received atomic.Int32
	var allInFlight sync.WaitGroup
	allInFlight.Add(concurrency)
	f, client := newRunningService(t, func() int {
		if received.Add(1) <= concurrency {
			allInFlight.Done()
			allInFlight.Wait()
		}
		return http.StatusUnauthorized
	})
	validated := f.validations.Load()

	var requests sync.WaitGroup
	for range concurrency {
		requests.Go(func() {
			err := queryInventory(t.Context(), client)
			if err == nil || errors.Is(err, auth.ErrLoginRequired) || !strings.Contains(err.Error(), "401") {
				t.Errorf("复核通过但仍被拒绝时应说明状态码，实际为 %v", err)
			}
		})
	}
	requests.Wait()

	if received.Load() != 2*concurrency {
		t.Fatalf("每个请求应只重试一次，共收到 %d 次", received.Load())
	}
	if revalidated := f.validations.Load() - validated; revalidated < 1 || revalidated > concurrency {
		t.Fatalf("复核次数超出范围: %d", revalidated)
	}
}
