package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/storage"
)

func TestRunHealthcheckLoadsPrimaryOrBackup(t *testing.T) {
	t.Parallel()
	healthy, err := storage.MarshalJSONFile(app.RuntimeState{Healthy: true, UpdatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		primary  []byte
		backup   []byte
		wantCode int
	}{
		{name: "健康主文件", primary: healthy},
		{name: "仅有健康备份", backup: healthy},
		{name: "损坏主文件回退健康备份", primary: []byte("{broken"), backup: healthy},
		{name: "缺失主备", wantCode: 1},
		{name: "损坏主备", primary: []byte("{broken"), backup: []byte("{broken"), wantCode: 1},
		{name: "缺少心跳", primary: []byte(`{"healthy":true}`), wantCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtimeDir := filepath.Join(t.TempDir(), "runtime")
			layout, err := runtime.ResolveLayout(runtimeDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(layout.StateDir, 0o755); err != nil {
				t.Fatal(err)
			}
			for path, data := range map[string][]byte{layout.StateFile: tc.primary, layout.StateFile + ".bak": tc.backup} {
				if data != nil {
					if err := os.WriteFile(path, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if code := runHealthcheck(runtimeDir); code != tc.wantCode {
				t.Errorf("健康检查退出码不匹配, got=%d want=%d", code, tc.wantCode)
			}
		})
	}
}

func TestHealthcheckState(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	healthyState := app.RuntimeState{
		Healthy:   true,
		UpdatedAt: now.Add(-time.Minute),
		Auth:      app.AuthStatus{LoggedIn: true},
	}

	cases := []struct {
		name    string
		mutate  func(*app.RuntimeState)
		wantErr string
	}{
		{name: "健康", mutate: func(*app.RuntimeState) {}, wantErr: ""},
		{name: "心跳停止", mutate: func(s *app.RuntimeState) {
			s.UpdatedAt = now.Add(-6 * time.Minute)
		}, wantErr: "心跳"},
		{name: "等待登录", mutate: func(s *app.RuntimeState) {
			s.Healthy = false
			s.Auth.LoggedIn = false
		}, wantErr: "登录"},
		{name: "调度错误", mutate: func(s *app.RuntimeState) {
			s.Healthy = false
			s.Schedule.LastError = "持续失败"
		}, wantErr: "持续失败"},
		{name: "未登录时的启动错误", mutate: func(s *app.RuntimeState) {
			s.Healthy = false
			s.Auth.LoggedIn = false
			s.LastError = "代理拒绝连接"
		}, wantErr: "代理拒绝连接"},
		{name: "启动错误先于上次运行留下的调度错误", mutate: func(s *app.RuntimeState) {
			s.Healthy = false
			s.LastError = "代理拒绝连接"
			s.Schedule.LastError = "持续失败"
		}, wantErr: "代理拒绝连接"},
		{name: "运行中登录失效", mutate: func(s *app.RuntimeState) {
			s.Healthy = false
			s.Auth.LoggedIn = false
			s.Schedule.LastError = auth.ErrLoginRequired.Error()
		}, wantErr: auth.ErrLoginRequired.Error()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := healthyState
			tc.mutate(&state)
			err := healthcheckState(state, now)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("应判定健康: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("错误信息应包含 %q: %v", tc.wantErr, err)
			}
		})
	}
}

func TestRunHealthcheckMissingStateFile(t *testing.T) {
	t.Parallel()

	if code := runHealthcheck(filepath.Join(t.TempDir(), "runtime")); code != 1 {
		t.Fatalf("状态文件缺失应返回 1: %d", code)
	}
}

func TestRunHealthcheckCorruptStateFile(t *testing.T) {
	t.Parallel()

	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	layout, err := runtime.ResolveLayout(runtimeDir)
	if err != nil {
		t.Fatalf("解析运行目录失败: %v", err)
	}
	if err := os.MkdirAll(layout.StateDir, 0o755); err != nil {
		t.Fatalf("创建状态目录失败: %v", err)
	}
	if err := os.WriteFile(layout.StateFile, []byte("不是合法的 JSON"), 0o644); err != nil {
		t.Fatalf("写入状态文件失败: %v", err)
	}

	if code := runHealthcheck(runtimeDir); code != 1 {
		t.Fatalf("状态文件损坏应返回 1: %d", code)
	}
}
