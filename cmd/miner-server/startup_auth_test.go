package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/scheduler"
)

func newStartupApplication(t *testing.T) (*app.App, *slog.Logger) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	application, err := app.New(app.Options{Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return application, logger
}

func TestStartupAuthenticationWaitsForNetwork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		application, logger := newStartupApplication(t)
		start := time.Now()
		failures := []error{
			errors.New("代理拒绝连接"),
			fmt.Errorf("请求超时: %w", context.DeadlineExceeded),
		}
		attempts := 0
		err := waitForAuthentication(t.Context(), func(context.Context) error {
			if attempts > 0 {
				last := failures[attempts-1].Error()
				if err := healthcheckState(application.RuntimeState(), time.Now()); err == nil || !strings.Contains(err.Error(), last) {
					t.Errorf("等待期间健康检查应显示 %q: %v", last, err)
				}
			}
			attempts++
			if attempts <= len(failures) {
				return failures[attempts-1]
			}
			return nil
		}, application, logger)
		if err != nil {
			t.Fatalf("网络恢复后应继续启动: %v", err)
		}
		if waited := time.Since(start); attempts != 3 || waited != 2*scheduler.DefaultErrorRetryDelay {
			t.Fatalf("重试节奏不符: attempts=%d waited=%s", attempts, waited)
		}
	})
}

func TestStartupAuthenticationDoesNotRetryLoginRequired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		application, _ := newStartupApplication(t)
		var logs strings.Builder
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		start := time.Now()
		attempts := 0
		err := waitForAuthentication(t.Context(), func(context.Context) error {
			attempts++
			return fmt.Errorf("%w；user_id 无效", auth.ErrLoginRequired)
		}, application, logger)
		if !errors.Is(err, auth.ErrLoginRequired) || attempts != 1 || time.Since(start) != 0 {
			t.Fatalf("需要登录时应立即返回: attempts=%d err=%v", attempts, err)
		}
		if code := failStartup(t.Context(), application, logger, "启动认证失败", err); code != 1 {
			t.Fatalf("需要登录时应以失败退出: %d", code)
		}
		if !strings.Contains(logs.String(), "miner-server -login") {
			t.Fatalf("应说明怎样登录: %s", logs.String())
		}
	})
}

func TestStartupAuthenticationStopsOnSignal(t *testing.T) {
	const stopAfter = 10 * time.Second
	for _, test := range []struct {
		name     string
		validate func(context.Context) error
	}{
		{"等待重试时", func(context.Context) error { return errors.New("代理拒绝连接") }},
		{"请求进行中", func(ctx context.Context) error {
			<-ctx.Done()
			return fmt.Errorf("请求 token validate 失败: %w", ctx.Err())
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				application, logger := newStartupApplication(t)
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(stopAfter, cancel)
				start := time.Now()
				err := waitForAuthentication(ctx, test.validate, application, logger)
				if !errors.Is(err, context.Canceled) || time.Since(start) != stopAfter {
					t.Fatalf("收到停止信号应立即返回: waited=%s err=%v", time.Since(start), err)
				}
				if code := failStartup(ctx, application, logger, "启动认证失败", err); code != 0 {
					t.Fatalf("启动期间停止应正常退出: %d", code)
				}
				if last := application.RuntimeState().LastError; strings.Contains(last, context.Canceled.Error()) {
					t.Fatalf("停止信号被记成失败: %s", last)
				}
			})
		})
	}
}

func TestNoninteractiveStartupValidatesBeforeOpeningAccountProgress(t *testing.T) {
	f := newAuthFixture(t)
	if err := ensureStartupLogin(context.Background(), false, f.state.Validate, nil, nil); err != nil {
		t.Fatal(err)
	}
	if f.state.Snapshot().UserID != 0 {
		t.Fatal("此边界应尚未执行认证")
	}
	if err := f.state.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	stores, err := initializeAccountProgress(f.layout, f.state, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("非交互启动无法初始化账号存储: %v", err)
	}
	if f.state.Snapshot().UserID != 7 {
		t.Fatal("未使用验证后的身份")
	}
	now := time.Now().UTC()
	if err := stores.watch.Record("campaign", "drop", 1, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	files, err := f.layout.ProgressFilesForUser(7)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(files.ProgressFile); err != nil {
		t.Fatal("记录没有写入对应账号文件")
	}
}

func TestAccountProgressStartupAuthenticationFailureDoesNotCreateAccountFiles(t *testing.T) {
	for _, mode := range []string{"network", "login-required", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			f := newAuthFixture(t)
			if mode == "network" {
				f.validateStatus.Store(http.StatusServiceUnavailable)
			} else {
				f.validateStatus.Store(http.StatusUnauthorized)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			if err := f.state.Validate(ctx); err == nil {
				t.Fatal("认证应失败")
			}
			if _, err := initializeAccountProgress(f.layout, f.state, slog.New(slog.DiscardHandler)); err == nil {
				t.Fatal("认证失败应阻止初始化账号存储")
			}
			if _, err := os.Stat(filepath.Join(f.layout.StateDir, "accounts")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("认证失败时不应创建账号目录: %v", err)
			}
		})
	}
}
