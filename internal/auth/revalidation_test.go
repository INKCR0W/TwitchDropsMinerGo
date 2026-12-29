package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"twitchdropsminergo/internal/httpclient"
)

var loginClients = map[string]string{
	"浏览器登录": httpclient.AndroidAppClient.ClientID,
	"设备码登录": httpclient.TVAppClient.ClientID,
}

const savedToken = "saved-secret"

type revalidationFixture struct {
	state       *State
	cookiesPath string
	now         time.Time
	logs        bytes.Buffer
	reply       atomic.Value
	requests    atomic.Int32
}

func respondWith(status int) func() int {
	return func() int { return status }
}

// newRevalidationFixture 返回 Cookie 中已有 token、尚未校验过的认证状态
func newRevalidationFixture(t *testing.T, clientID string) *revalidationFixture {
	t.Helper()
	f := &revalidationFixture{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.reply.Store(respondWith(http.StatusOK))
	f.state, f.cookiesPath = sessionTestStateReplying(t, func() int {
		f.requests.Add(1)
		return f.reply.Load().(func() int)()
	}, clientID, "42")
	f.state.clientInfo.ClientID = clientID
	f.state.now = func() time.Time { return f.now }
	f.state.logger = slog.New(slog.NewTextHandler(&f.logs, nil))
	f.state.updatePersistentCookies(savedToken, "42")
	return f
}

func (f *revalidationFixture) mustValidate(t *testing.T) {
	t.Helper()
	if err := f.state.Validate(t.Context()); err != nil {
		t.Fatalf("登录应可继续使用: %v", err)
	}
	if snapshot := f.state.Snapshot(); snapshot.UserID != 42 || snapshot.AccessToken != savedToken {
		t.Fatalf("登录信息不匹配: user=%d", snapshot.UserID)
	}
}

func (f *revalidationFixture) mustValidateWithoutRequest(t *testing.T) {
	t.Helper()
	before := f.requests.Load()
	f.mustValidate(t)
	if f.requests.Load() != before {
		t.Fatal("下一次复核前不应再请求校验端点")
	}
}

func (f *revalidationFixture) mustRevalidate(t *testing.T) {
	t.Helper()
	before := f.requests.Load()
	f.mustValidate(t)
	if f.requests.Load() == before {
		t.Fatal("到期后应重新请求校验端点")
	}
}

func (f *revalidationFixture) warnings() int {
	return strings.Count(f.logs.String(), "level=WARN")
}

// blockCookieFile 用普通文件占住 Cookie 所在目录的位置，让之后的保存都失败
func (f *revalidationFixture) blockCookieFile(t *testing.T) {
	t.Helper()
	directory := filepath.Dir(f.cookiesPath)
	if err := os.RemoveAll(directory); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(directory, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRevalidatedLoginSurvivesCookieSaveFailure(t *testing.T) {
	for name, clientID := range loginClients {
		t.Run(name, func(t *testing.T) {
			f := newRevalidationFixture(t, clientID)
			f.mustValidate(t)
			f.blockCookieFile(t)

			f.now = f.now.Add(time.Hour)
			f.mustRevalidate(t)
			f.now = f.now.Add(time.Hour - time.Second)
			f.mustValidateWithoutRequest(t)
			if f.warnings() != 1 || !strings.Contains(f.logs.String(), "Cookie") {
				t.Fatalf("应有一条保存失败的警告: %s", f.logs.String())
			}
			if strings.Contains(f.logs.String(), savedToken) {
				t.Fatal("日志包含凭据")
			}
		})
	}
}

func TestNewLoginReportsCookieSaveFailure(t *testing.T) {
	importSession := func(ctx context.Context, state *State) error {
		return state.ImportSession(ctx, Session{Version: SessionVersion, ClientID: state.clientInfo.ClientID, AccessToken: "new-token"})
	}
	for name, clientID := range loginClients {
		t.Run("首次登录/"+name, func(t *testing.T) {
			f := newRevalidationFixture(t, clientID)
			f.blockCookieFile(t)
			for range 2 {
				if err := f.state.Validate(t.Context()); err == nil || !strings.Contains(err.Error(), "保存认证 Cookie 失败") {
					t.Fatalf("保存失败应一直报告，实际为 %v", err)
				}
			}
		})
	}
	t.Run("导入", func(t *testing.T) {
		f := newRevalidationFixture(t, httpclient.AndroidAppClient.ClientID)
		f.mustValidate(t)
		f.blockCookieFile(t)
		if err := importSession(t.Context(), f.state); err == nil || !strings.Contains(err.Error(), "保存认证 Cookie 失败") {
			t.Fatalf("保存失败应报告给导入方，实际为 %v", err)
		}
		f.mustValidateWithoutRequest(t)
	})
}

func TestLoginIsReusedWhileRevalidationIsUnavailable(t *testing.T) {
	failures := map[string]func() int{
		"服务端错误": respondWith(http.StatusServiceUnavailable),
		"限流":    respondWith(http.StatusTooManyRequests),
		"网络错误":  func() int { panic(http.ErrAbortHandler) },
	}
	for clientName, clientID := range loginClients {
		for failureName, failure := range failures {
			t.Run(clientName+"/"+failureName, func(t *testing.T) {
				f := newRevalidationFixture(t, clientID)
				f.mustValidate(t)

				f.reply.Store(failure)
				f.now = f.now.Add(time.Hour)
				const failedCycles = 2
				for range failedCycles {
					f.mustRevalidate(t)
					f.now = f.now.Add(time.Hour - time.Second)
					f.mustValidateWithoutRequest(t)
					f.now = f.now.Add(time.Second)
				}
				if f.warnings() != failedCycles {
					t.Fatalf("每次沿用应只有一条警告: %s", f.logs.String())
				}

				f.reply.Store(respondWith(http.StatusOK))
				f.mustRevalidate(t)
				f.now = f.now.Add(time.Hour - time.Second)
				f.mustValidateWithoutRequest(t)
				if f.warnings() != failedCycles {
					t.Fatalf("恢复后不应再有警告: %s", f.logs.String())
				}
			})
		}
	}
}

func TestLoginIsNotReusedAfterRejectionOrUnexpectedReply(t *testing.T) {
	unavailable := respondWith(http.StatusServiceUnavailable)
	for name, reject := range map[string]func(*testing.T, *revalidationFixture){
		"复核前被拒绝": func(_ *testing.T, f *revalidationFixture) {
			f.state.Invalidate()
			f.reply.Store(unavailable)
		},
		"被拒绝后又请求复核": func(_ *testing.T, f *revalidationFixture) {
			f.state.Invalidate()
			f.state.RequestRevalidation()
			f.reply.Store(unavailable)
		},
		"沿用期间被拒绝": func(t *testing.T, f *revalidationFixture) {
			f.reply.Store(unavailable)
			f.mustRevalidate(t)
			f.state.Invalidate()
		},
		"复核进行中被拒绝": func(_ *testing.T, f *revalidationFixture) {
			f.reply.Store(func() int {
				f.state.Invalidate()
				return http.StatusServiceUnavailable
			})
		},
		"复核确认失效": func(t *testing.T, f *revalidationFixture) {
			f.reply.Store(respondWith(http.StatusUnauthorized))
			if err := f.state.Validate(t.Context()); !errors.Is(err, ErrLoginRequired) {
				t.Fatalf("应立即要求登录，实际为 %v", err)
			}
			f.reply.Store(unavailable)
		},
		"端点返回意外状态码": func(_ *testing.T, f *revalidationFixture) {
			f.reply.Store(respondWith(http.StatusForbidden))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRevalidationFixture(t, httpclient.AndroidAppClient.ClientID)
			f.mustValidate(t)
			f.now = f.now.Add(time.Hour)
			reject(t, f)
			for range 2 {
				before := f.requests.Load()
				if err := f.state.Validate(t.Context()); err == nil || errors.Is(err, ErrLoginRequired) {
					t.Fatalf("不应沿用登录，实际为 %v", err)
				}
				if f.requests.Load() == before {
					t.Fatal("没有可沿用的结果时每次都应重新校验")
				}
			}
		})
	}
}

func TestRequestedRevalidationReusesLoginOnlyWhileUnavailable(t *testing.T) {
	f := newRevalidationFixture(t, httpclient.AndroidAppClient.ClientID)
	f.mustValidate(t)

	f.reply.Store(respondWith(http.StatusServiceUnavailable))
	f.state.RequestRevalidation()
	f.mustRevalidate(t)
	f.mustValidateWithoutRequest(t)

	f.reply.Store(respondWith(http.StatusUnauthorized))
	f.state.RequestRevalidation()
	if err := f.state.Validate(t.Context()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("确认失效后应要求登录，实际为 %v", err)
	}
}

func TestCanceledRevalidationIsNotReuse(t *testing.T) {
	f := newRevalidationFixture(t, httpclient.AndroidAppClient.ClientID)
	f.mustValidate(t)
	f.now = f.now.Add(time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	f.reply.Store(func() int {
		cancel()
		return http.StatusServiceUnavailable
	})
	if err := f.state.Validate(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled，实际为 %v", err)
	}

	f.reply.Store(respondWith(http.StatusOK))
	f.mustRevalidate(t)
}
