package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/gql"
)

type unlimited struct{}

func (unlimited) Wait(context.Context) error { return nil }

// newRunningService 返回已登录并绑定账号的认证状态，以及接到它的 GQL 客户端
// reply 决定假 GQL 服务器对各个 Authorization 返回的状态码，可能被并发调用
func newRunningService(t *testing.T, reply func(authorization string) int) (*portableFixture, *gql.Client) {
	t.Helper()
	f := newPortableFixture(t, "old-token")
	f.newUserID.Store(7)
	if err := f.state.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.BindUser(t.Context()); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("读取 GQL 请求失败: %v", err)
		}
		status := reply(r.Header.Get("Authorization"))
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

func rejectOldToken(authorization string) int {
	if authorization == "OAuth old-token" {
		return http.StatusUnauthorized
	}
	return http.StatusOK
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
			f, client := newRunningService(t, rejectOldToken)
			f.oldStatus.Store(http.StatusUnauthorized)
			if err := request(t.Context(), client); !errors.Is(err, auth.ErrLoginRequired) {
				t.Fatalf("应立即提示需要登录，实际为 %v", err)
			}
			if f.state.Snapshot().UserID != 0 {
				t.Fatal("登录失效后仍显示已登录")
			}
		})
	}
}

func TestRevokedTokenImportsNewSessionWithinSameRequest(t *testing.T) {
	for name, request := range gqlRequests {
		t.Run(name, func(t *testing.T) {
			f, client := newRunningService(t, rejectOldToken)
			f.oldStatus.Store(http.StatusUnauthorized)
			writePortableSession(t, f.layout.SessionFile)
			if err := request(t.Context(), client); err != nil {
				t.Fatalf("导入新会话后应重试成功: %v", err)
			}
			if snapshot := f.state.Snapshot(); snapshot.UserID != 7 || snapshot.AccessToken != "new-token" {
				t.Fatal("没有换用新会话")
			}
			if _, err := os.Stat(f.layout.SessionFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("成功导入后未消耗交换文件")
			}
		})
	}
}

func TestRejectedRequestKeepsLoginWhenRevalidationIsUnavailable(t *testing.T) {
	var rejected atomic.Bool
	rejected.Store(true)
	f, client := newRunningService(t, func(string) int {
		if rejected.Load() {
			return http.StatusUnauthorized
		}
		return http.StatusOK
	})
	f.oldStatus.Store(http.StatusServiceUnavailable)
	writePortableSession(t, f.layout.SessionFile)
	if err := queryInventory(t.Context(), client); err == nil || errors.Is(err, auth.ErrLoginRequired) || !strings.Contains(err.Error(), "token validate") {
		t.Fatalf("应返回复核失败而不是需要登录，实际为 %v", err)
	}
	if snapshot := f.state.Snapshot(); snapshot.UserID != 7 || snapshot.AccessToken != "old-token" || f.newCalls.Load() != 0 {
		t.Fatal("复核端点暂时出错时不应丢弃当前登录或导入新会话")
	}

	rejected.Store(false)
	f.oldStatus.Store(http.StatusOK)
	if err := queryInventory(t.Context(), client); err != nil {
		t.Fatalf("复核端点恢复后应继续使用原登录: %v", err)
	}
}

func TestConcurrentRejectionsRevalidateAtMostOncePerRequest(t *testing.T) {
	const concurrency = 8
	var received atomic.Int32
	var allInFlight sync.WaitGroup
	allInFlight.Add(concurrency)
	f, client := newRunningService(t, func(string) int {
		if received.Add(1) <= concurrency {
			allInFlight.Done()
			allInFlight.Wait()
		}
		return http.StatusUnauthorized
	})
	validated := f.oldCalls.Load()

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
	if revalidated := f.oldCalls.Load() - validated; revalidated < 1 || revalidated > concurrency {
		t.Fatalf("复核次数超出范围: %d", revalidated)
	}
}

func TestLateRejectionOfOldTokenKeepsImportedLogin(t *testing.T) {
	var received atomic.Int32
	arrived, release := make(chan struct{}), make(chan struct{})
	f, client := newRunningService(t, func(authorization string) int {
		if received.Add(1) == 1 {
			close(arrived)
			<-release
		}
		return rejectOldToken(authorization)
	})
	late := make(chan error, 1)
	go func() { late <- queryInventory(t.Context(), client) }()
	<-arrived

	f.oldStatus.Store(http.StatusUnauthorized)
	writePortableSession(t, f.layout.SessionFile)
	importErr := queryInventory(t.Context(), client)
	imported := f.newCalls.Load()
	close(release)
	lateErr := <-late
	if importErr != nil || imported != 1 {
		t.Fatalf("应先导入新会话: validated=%d err=%v", imported, importErr)
	}
	if lateErr != nil {
		t.Fatalf("迟到的旧请求应换用新会话重试成功: %v", lateErr)
	}
	if err := queryInventory(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	if snapshot := f.state.Snapshot(); snapshot.UserID != 7 || snapshot.AccessToken != "new-token" || f.newCalls.Load() != 2 {
		t.Fatalf("新会话最多多复核一次，实际校验 %d 次", f.newCalls.Load())
	}
}
