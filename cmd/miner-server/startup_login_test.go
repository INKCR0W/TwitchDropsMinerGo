package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/scheduler"
	"twitchdropsminergo/internal/storage/storagetest"
)

func TestStartupLoginDoesNotContinueAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := ensureStartupLogin(ctx, true, func(context.Context) error {
		cancel()
		return auth.ErrLoginRequired
	}, func(context.Context) error {
		t.Fatal("cancelled startup asked for browser login")
		return nil
	}, logger)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("startup cancellation lost")
	}
}

func TestStartupLoginPreservesBackgroundAndTransientErrorBehavior(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, test := range []struct {
		name        string
		interactive bool
		validateErr error
		validates   bool
		logins      bool
	}{
		{"background", false, auth.ErrLoginRequired, false, false},
		{"valid cookie", true, nil, true, false},
		{"missing login", true, auth.ErrLoginRequired, true, true},
		{"transient network", true, errors.New("network unavailable"), true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			validated, loggedIn := false, false
			err := ensureStartupLogin(context.Background(), test.interactive, func(context.Context) error {
				validated = true
				return test.validateErr
			}, func(context.Context) error {
				loggedIn = true
				return nil
			}, logger)
			if err != nil || validated != test.validates || loggedIn != test.logins {
				t.Fatal("startup login changed background or retry behavior")
			}
		})
	}
}

func TestStartupExplainsWhyLeftoverSessionIsNotUsed(t *testing.T) {
	for _, test := range []struct {
		name       string
		prepare    func(*testing.T, *portableFixture)
		needsLogin bool
		reason     string
	}{
		{"格式无效", func(t *testing.T, f *portableFixture) {
			if err := os.WriteFile(f.layout.SessionFile, []byte("not a session"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, true, "格式无效"},
		{"登录被拒绝", func(_ *testing.T, f *portableFixture) { f.newStatus.Store(http.StatusUnauthorized) }, true, "HTTP 401"},
		{"暂时连不上", func(_ *testing.T, f *portableFixture) { f.newStatus.Store(http.StatusServiceUnavailable) }, false, "状态码 503"},
		{"没能存进磁盘", func(t *testing.T, f *portableFixture) { t.Cleanup(storagetest.BlockSaves(t, f.layout.CookiesFile)) }, false, "保存认证 Cookie 失败"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPortableFixture(t, "")
			writePortableSession(t, f.layout.SessionFile)
			test.prepare(t, f)

			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			prompted := false
			err := ensureStartupLogin(t.Context(), true, f.state.Validate, func(context.Context) error {
				prompted = true
				return nil
			}, logger)
			if err != nil || prompted != test.needsLogin {
				t.Fatalf("终端启动: prompted=%t err=%v", prompted, err)
			}
			if !strings.Contains(logs.String(), test.reason) || !mentionsPath(logs.String(), f.layout.SessionFile) {
				t.Fatalf("终端启动应说明会话文件为什么不能用: %s", logs.String())
			}
			if !test.needsLogin {
				return
			}

			logs.Reset()
			application, _ := newStartupApplication(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err = waitForAuthentication(ctx, f.state.Validate, application, logger)
			if code := failStartup(ctx, application, logger, "启动认证失败", err); code != 1 {
				t.Fatalf("后台启动应以失败退出: code=%d err=%v", code, err)
			}
			if !strings.Contains(logs.String(), "miner-server -login") || !strings.Contains(logs.String(), test.reason) {
				t.Fatalf("后台启动应提示登录并说明原因: %s", logs.String())
			}
			if strings.Contains(logs.String(), "new-token") {
				t.Fatal("日志包含凭据")
			}
		})
	}
}

func TestBackgroundStartupWaitsUntilSessionCanBeSaved(t *testing.T) {
	layout := newLayout(t)
	writePortableSession(t, layout.SessionFile)
	unblock := storagetest.BlockSaves(t, layout.CookiesFile)
	synctest.Test(t, func(t *testing.T) {
		validate := validateEndpoint(t, func(string) int { return http.StatusOK })
		serveTwitch(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				http.SetCookie(w, &http.Cookie{Name: "unique_id", Value: "device", Path: "/"})
				return
			}
			validate(w, r)
		})
		application, logger := newStartupApplication(t)
		base, client, err := newSessionAuthState(layout, config.DefaultSettings(), logger)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		}()
		state := &portableAuthState{State: base, sessionFile: layout.SessionFile, logger: logger}

		start := time.Now()
		time.AfterFunc(scheduler.DefaultErrorRetryDelay/2, func() {
			if last := application.RuntimeState().LastError; !strings.Contains(last, "保存认证 Cookie 失败") {
				t.Errorf("等待期间应记录没能保存的原因: %q", last)
			}
			unblock()
		})
		if err := waitForAuthentication(t.Context(), state.Validate, application, logger); err != nil {
			t.Fatalf("恢复写入后应登录成功: %v", err)
		}
		if waited := time.Since(start); waited != scheduler.DefaultErrorRetryDelay {
			t.Fatalf("应在下一次重试时登录成功: waited=%s", waited)
		}
		if savedLoginCookie(t, layout) != "new-token" {
			t.Fatal("登录没有保存")
		}
	})
}
