package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/runtime"
)

func TestSessionImportRejectsMalformedInputWithoutChangingCookies(t *testing.T) {
	layout, err := runtime.ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	before := []byte(`{"schema_version":1,"cookies":{}}`)
	if err := os.WriteFile(layout.CookiesFile, before, 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if code := runSessionImport(t.Context(), layout, config.DefaultSettings(), logger, "-", strings.NewReader(`{"access_token":"not-a-valid-session"}`), &output); code != 1 {
		t.Fatalf("导入无效会话返回 %d", code)
	}
	after, err := os.ReadFile(layout.CookiesFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || output.Len() != 0 {
		t.Fatal("无效导入更改了已有会话或输出了凭据")
	}
}

func TestSessionImportStopsWhenInterrupted(t *testing.T) {
	t.Run("waiting for file lock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), runtime.SessionFileName)
		lock, err := runtime.AcquireSessionLock(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := lock.Close(); err != nil {
				t.Error(err)
			}
		}()
		waiting := make(chan struct{})
		close(waiting)
		interruptSessionImport(t, config.DefaultSettings(), path, nil, waiting)
	})
	t.Run("waiting for stdin", func(t *testing.T) {
		input, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		waiting := make(chan struct{})
		go func() {
			// 管道写入在对端读取后才返回，此时导入正在等待后续输入
			_, _ = io.WriteString(writer, `{"version":`)
			close(waiting)
		}()
		interruptSessionImport(t, config.DefaultSettings(), "-", input, waiting)
	})
	t.Run("validating token", func(t *testing.T) {
		stalled := make(chan struct{}, 1)
		proxy := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			stalled <- struct{}{}
			<-r.Context().Done()
		}))
		defer proxy.Close()
		settings := config.DefaultSettings()
		settings.Proxy = proxy.URL
		input := strings.NewReader(`{"version":1,"client_id":"` + httpclient.AndroidAppClient.ClientID + `","access_token":"new-token"}`)
		interruptSessionImport(t, settings, "-", input, stalled)
	})
}

func interruptSessionImport(t *testing.T, settings config.Settings, path string, stdin io.Reader, waiting <-chan struct{}) {
	t.Helper()
	layout, err := runtime.ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	var output, logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	exited := make(chan int, 1)
	go func() { exited <- runSessionImport(ctx, layout, settings, logger, path, stdin, &output) }()
	select {
	case <-waiting:
	case code := <-exited:
		t.Fatalf("导入未等到中断就已结束: code=%d logs=%s", code, logs.String())
	}
	cancel()
	select {
	case code := <-exited:
		if code != 1 || output.Len() != 0 || !strings.Contains(logs.String(), "会话导入已中断") {
			t.Fatalf("中断后的结果错误: code=%d output=%q logs=%s", code, output.String(), logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 已取消，导入仍未返回")
	}
}

func TestSessionImportArgs(t *testing.T) {
	options, err := parseArgs([]string{"-import-session", "-"})
	if err != nil || options.ImportSession != "-" {
		t.Fatalf("导入参数解析失败: %v", err)
	}
	if _, err := parseArgs([]string{"-healthcheck", "-import-session", "-"}); err == nil {
		t.Fatal("应拒绝混用导入和健康检查")
	}
}
