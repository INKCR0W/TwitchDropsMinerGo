package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/runtime"
)

func TestRunExitsOnBrokenSettingsWithoutUsingBackup(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "settings.json")
	files := map[string]string{
		path:          `{"priority":["New Game",]}`,
		path + ".bak": `{"priority":["Old Game"]}`,
	}
	for name, content := range files {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 配置若被接受，登录会因连不上 Twitch 以退出码 1 结束
	refuseTwitchConnections(t)
	if code := runCLI(t, []string{"-runtime-dir", directory, "-login"}); code != 4 {
		t.Errorf("配置写错时应以退出码 4 结束, got=%d", code)
	}
	for name, content := range files {
		if got, err := os.ReadFile(name); err != nil || string(got) != content {
			t.Errorf("%s 应保持不变, got=%q err=%v", name, got, err)
		}
	}
}

func TestRunNormalizesSettingsAndKeepsUserBackup(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "settings.json")
	const content, backup = `{"priority":["New Game"]}`, `{"priority":["Old Game"]}`
	for name, data := range map[string]string{path: content, path + ".bak": backup} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 目录占住状态文件路径，使启动在联网前失败
	if err := os.MkdirAll(filepath.Join(directory, "state", "state.json"), 0o755); err != nil {
		t.Fatal(err)
	}

	if code := runCLI(t, []string{"-runtime-dir", directory}); code != 1 {
		t.Fatalf("状态文件无法读取时应启动失败, got=%d", code)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) == content || !strings.Contains(string(got), "New Game") {
		t.Errorf("配置应规范化并保留新内容, got=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(path + ".bak"); err != nil || string(got) != backup {
		t.Errorf("用户备份应保持不变, got=%q err=%v", got, err)
	}
}

func TestRunCreatesSettingsForLogin(t *testing.T) {
	refuseTwitchConnections(t)
	directory := t.TempDir()
	if code := runCLI(t, []string{"-runtime-dir", directory, "-login"}); code != 1 {
		t.Errorf("应以失败退出, got=%d", code)
	}
	if got, err := os.ReadFile(filepath.Join(directory, "settings.json")); err != nil || !strings.Contains(string(got), `"proxy"`) {
		t.Errorf("用户应有地方填写代理, got=%q err=%v", got, err)
	}
}

func TestRunRefusesToStartOrLoginWhileServiceIsRunning(t *testing.T) {
	layout := newLayout(t)
	lock, err := runtime.AcquireInstanceLock(layout.LockFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, args := range [][]string{nil, {"-login"}} {
		if code := runCLI(t, append([]string{"-runtime-dir", layout.RootDir}, args...)); code != 3 {
			t.Errorf("已有服务运行时应拒绝启动: args=%v code=%d", args, code)
		}
	}
}

func TestSyncSettingsFileMentionsBackupOnlyWhenCreating(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		existing []string
		want     bool
	}{
		{"没有配置和备份", nil, false},
		{"只有备份", []string{".bak"}, true},
		{"配置和备份都在", []string{"", ".bak"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "settings.json")
			for _, suffix := range tc.existing {
				if err := os.WriteFile(path+suffix, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			syncSettingsFile(slog.New(slog.NewJSONHandler(&output, nil)), path, config.DefaultSettings())

			backup, err := json.Marshal(path + ".bak")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(output.String(), string(backup)); got != tc.want {
				t.Errorf("备份提示 got=%t want=%t:\n%s", got, tc.want, output.String())
			}
		})
	}
}

func TestSyncSettingsFileWarnsWhenWriteFails(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	syncSettingsFile(slog.New(slog.NewTextHandler(&output, nil)), path, config.DefaultSettings())
	if logs := output.String(); !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "error=") {
		t.Fatalf("配置无法更新时应告警并说明原因: %q", logs)
	}
}
