package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/storage/storagetest"
)

func TestPortableAuthUsesValidCookieWithoutReadingExport(t *testing.T) {
	f := newPortableFixture(t, "old-token")
	invalid := []byte("unreadable session format")
	if err := os.WriteFile(f.layout.SessionFile, invalid, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.state.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(f.layout.SessionFile)
	if err != nil || !bytes.Equal(data, invalid) {
		t.Fatal("有效cookie时触碰了交换文件")
	}
	if _, err := os.Stat(f.layout.SessionFile + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("有效cookie时进入了默认会话读取流程")
	}
	if f.oldCalls.Load() != 1 || f.newCalls.Load() != 0 || f.state.Snapshot().UserID != 7 {
		t.Fatal("有效cookie未优先保留")
	}
}

func TestPortableAuthFallsBackOnlyWhenCookieRequiresLogin(t *testing.T) {
	for _, cookie := range []string{"", "old-token"} {
		t.Run(cookie, func(t *testing.T) {
			f := newPortableFixture(t, cookie)
			f.oldStatus.Store(http.StatusUnauthorized)
			writePortableSession(t, f.layout.SessionFile)
			headers, err := f.state.HeadersProvider(auth.HeadersOptions{GQL: true})(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if headers.Get("Authorization") != "OAuth new-token" || headers.Get("Client-Id") != httpclient.AndroidAppClient.ClientID || headers.Get("X-Device-Id") != "device" {
				t.Fatal("回退导入后请求头未使用已校验的新会话")
			}
			if _, err := os.Stat(f.layout.SessionFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("成功回退后未消耗交换文件")
			}
			if f.newCalls.Load() != 1 || f.deviceCalls.Load() != 1 || f.state.Snapshot().UserID != 42 {
				t.Fatal("回退导入重复校验或未初始化设备")
			}
		})
	}
}

func TestPortableAuthNetworkFailureDoesNotReadExport(t *testing.T) {
	f := newPortableFixture(t, "old-token")
	f.oldStatus.Store(http.StatusServiceUnavailable)
	writePortableSession(t, f.layout.SessionFile)
	before, err := os.ReadFile(f.layout.CookiesFile)
	if err != nil {
		t.Fatal(err)
	}
	err = f.state.Validate(context.Background())
	if err == nil || errors.Is(err, auth.ErrLoginRequired) {
		t.Fatalf("网络失败误判为登录失效: %v", err)
	}
	after, readErr := os.ReadFile(f.layout.CookiesFile)
	if readErr != nil || !bytes.Equal(before, after) || f.newCalls.Load() != 0 {
		t.Fatal("网络失败覆盖了cookie或读取新会话")
	}
	if _, err := os.Stat(f.layout.SessionFile + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("网络失败进入了默认会话导入")
	}
	f.oldStatus.Store(http.StatusOK)
	if err := f.state.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.state.Snapshot().UserID != 7 {
		t.Fatal("网络恢复后未继续使用旧cookie")
	}
	if _, err := os.Stat(f.layout.SessionFile); err != nil {
		t.Fatal("网络恢复后误消费新会话")
	}
}

func TestPortableAuthRetriesDefaultImportAfterNetworkRecovery(t *testing.T) {
	f := newPortableFixture(t, "")
	f.newStatus.Store(http.StatusServiceUnavailable)
	writePortableSession(t, f.layout.SessionFile)
	if err := f.state.Validate(context.Background()); err == nil || errors.Is(err, auth.ErrLoginRequired) {
		t.Fatalf("暂时连不上时应报告可重试的错误: %v", err)
	}
	if _, err := os.Stat(f.layout.SessionFile); err != nil {
		t.Fatal("导入网络失败丢失了交换文件")
	}
	f.newStatus.Store(http.StatusOK)
	if err := f.state.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.newCalls.Load() != 2 || f.state.Snapshot().UserID != 42 {
		t.Fatal("正常认证重试未再次尝试默认会话")
	}
}

func TestPortableAuthUnusableSessionRequiresLogin(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*testing.T, *portableFixture)
		reason  string
	}{
		{"格式无效", func(t *testing.T, f *portableFixture) {
			if err := os.WriteFile(f.layout.SessionFile, []byte(`{"access_token":"new-token"`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "格式无效"},
		{"登录被拒绝", func(_ *testing.T, f *portableFixture) { f.newStatus.Store(http.StatusUnauthorized) }, "HTTP 401"},
		{"属于其他账号", func(_ *testing.T, f *portableFixture) { f.newUserID.Store(42) }, "已绑定其他账号"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPortableFixture(t, "old-token")
			if err := f.state.Validate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := f.state.BindUser(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.state.Invalidate()
			f.oldStatus.Store(http.StatusUnauthorized)
			f.newUserID.Store(7)
			writePortableSession(t, f.layout.SessionFile)
			test.prepare(t, f)

			err := f.state.Validate(t.Context())
			if !errors.Is(err, auth.ErrLoginRequired) || !strings.Contains(err.Error(), test.reason) || !strings.Contains(err.Error(), f.layout.SessionFile) {
				t.Fatalf("应要求登录并说明会话文件为什么不能用: %v", err)
			}
			if strings.Contains(err.Error()+f.logs.String(), "new-token") {
				t.Fatal("错误或日志包含凭据")
			}
			if _, err := os.Stat(f.layout.SessionFile); err != nil {
				t.Fatalf("不能使用的会话文件应保留: %v", err)
			}
		})
	}
}

func TestPortableAuthWaitingForSessionLockDoesNotRequireLogin(t *testing.T) {
	f := newPortableFixture(t, "")
	writePortableSession(t, f.layout.SessionFile)
	lock, err := runtime.AcquireSessionLock(t.Context(), f.layout.SessionFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := f.state.Validate(ctx); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, auth.ErrLoginRequired) {
		t.Fatalf("会话文件正在写入时应稍后重试: %v", err)
	}
}

func TestPortableAuthWarnsWhenImportSwitchesAccount(t *testing.T) {
	for _, test := range []struct {
		name, cookie string
		importedUser int64
		warns        bool
	}{
		{"另一个账号", "old-token", 42, true},
		{"同一个账号", "old-token", 7, false},
		{"以前没有登录", "", 42, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPortableFixture(t, test.cookie)
			f.oldStatus.Store(http.StatusUnauthorized)
			f.newUserID.Store(test.importedUser)
			writePortableSession(t, f.layout.SessionFile)
			if err := f.state.Validate(t.Context()); err != nil {
				t.Fatal(err)
			}
			logs := f.logs.String()
			if strings.Contains(logs, "level=WARN") != test.warns || strings.Contains(logs, "previous_user_id=7 user_id=42") != test.warns {
				t.Fatalf("只应在换账号时警告并写明两个账号: %s", logs)
			}
			if strings.Contains(logs, "new-token") {
				t.Fatal("日志包含凭据")
			}
		})
	}
}

func TestPortableAuthDoesNotSwitchAccountAfterFailedSave(t *testing.T) {
	f := newPortableFixture(t, "old-token")
	f.oldStatus.Store(http.StatusUnauthorized)
	writePortableSession(t, f.layout.SessionFile)
	unblock := storagetest.BlockSaves(t, f.layout.CookiesFile)
	if err := f.state.Validate(t.Context()); !errors.Is(err, auth.ErrLoginNotSaved) || errors.Is(err, auth.ErrLoginRequired) {
		t.Fatalf("Cookie 没有保存时应报告可重试的错误: %v", err)
	}
	if userID := f.state.SavedUserID(); userID != 7 || f.state.Snapshot().UserID == 42 {
		t.Fatalf("Cookie 没有保存时不应换账号: %d", userID)
	}
	unblock()
	if err := f.state.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.logs.String(), "previous_user_id=7 user_id=42") {
		t.Fatalf("恢复后换账号仍应警告: %s", f.logs.String())
	}
	if _, err := os.Stat(f.layout.SessionFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("导入成功后应移除会话文件")
	}
}

func TestPortableAuthMissingExportKeepsOriginalLoginBehavior(t *testing.T) {
	for _, cookie := range []string{"", "old-token"} {
		t.Run(cookie, func(t *testing.T) {
			f := newPortableFixture(t, cookie)
			f.oldStatus.Store(http.StatusUnauthorized)
			if err := f.state.Validate(context.Background()); !errors.Is(err, auth.ErrLoginRequired) {
				t.Fatalf("缺少导出文件时未保留原登录错误: %v", err)
			}
			want := int32(0)
			if cookie != "" {
				want = 1
			}
			if f.oldCalls.Load() != want || f.newCalls.Load() != 0 || f.deviceCalls.Load() != 0 {
				t.Fatal("缺少导出文件造成了多余网络请求")
			}
		})
	}
}

func TestPortableAuthExplicitImportCanReplaceValidCookie(t *testing.T) {
	f := newPortableFixture(t, "old-token")
	if err := f.state.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.state.ImportSession(context.Background(), auth.Session{Version: auth.SessionVersion, ClientID: httpclient.AndroidAppClient.ClientID, AccessToken: "new-token"}); err != nil {
		t.Fatal(err)
	}
	if err := f.state.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.state.Snapshot().UserID != 42 || f.state.Snapshot().AccessToken != "new-token" {
		t.Fatal("显式导入未能切换已登录账号")
	}
}

func TestPortableAuthStopsWaitingForStalledValidationWhenContextEnds(t *testing.T) {
	f := newPortableFixture(t, "old-token")
	f.stallValidation.Store(true)

	holderCtx, stopHolder := context.WithCancel(t.Context())
	holderDone := make(chan error, 1)
	go func() { holderDone <- f.state.Validate(holderCtx) }()
	defer func() {
		stopHolder()
		<-holderDone
	}()
	f.waitForStalledValidation(t)

	waiterCtx, cancelWaiter := context.WithCancel(t.Context())
	waiterDone := make(chan error, 1)
	go func() { waiterDone <- f.state.Validate(waiterCtx) }()
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("应返回 context.Canceled，实际为 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 已取消，不应继续等待正在进行的校验")
	}
}
