package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/runtime"
)

type sessionImportFunc func(context.Context, auth.Session) error

func (f sessionImportFunc) ImportSession(ctx context.Context, session auth.Session) error {
	return f(ctx, session)
}

func TestDefaultSessionMissingDoesNotTouchFilesOrImporter(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, runtime.SessionFileName)
	called := false
	imported, err := importDefaultSession(context.Background(), path, sessionImportFunc(func(context.Context, auth.Session) error {
		called = true
		return nil
	}), slog.New(slog.DiscardHandler))
	files, readErr := os.ReadDir(directory)
	if err != nil || readErr != nil || imported || called || len(files) != 0 {
		t.Fatalf("缺少默认会话不应创建文件或触发导入: imported=%v called=%v err=%v read=%v", imported, called, err, readErr)
	}
}

func TestDefaultSessionValidatesBeforeConsumingExport(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		client string
		valid  bool
	}{
		{"valid", 200, httpclient.AndroidAppClient.ClientID, true},
		{"expired", 401, httpclient.AndroidAppClient.ClientID, false},
		{"wrong client", 200, httpclient.TVAppClient.ClientID, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			layout, err := runtime.ResolveLayout(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := layout.Ensure(); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/validate" || r.Header.Get("Authorization") != "OAuth new-session-token" {
					t.Error("自动导入未使用校验接口或新会话")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(`{"client_id":"` + test.client + `","user_id":"42"}`))
			}))
			defer server.Close()
			client, err := httpclient.New(httpclient.Options{Settings: config.DefaultSettings(), CookiesPath: layout.CookiesFile, MaxAttempts: 1})
			if err != nil {
				t.Fatal(err)
			}
			address, err := url.Parse(httpclient.AndroidAppClient.ClientURL)
			if err != nil {
				t.Fatal(err)
			}
			client.CookieJar().SetCookies(address, []*http.Cookie{{Name: "auth-token", Value: "old-session-token", Path: "/"}})
			if err := client.CookieJar().Save(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(layout.CookiesFile)
			if err != nil {
				t.Fatal(err)
			}
			session := auth.Session{Version: auth.SessionVersion, ClientID: httpclient.AndroidAppClient.ClientID, AccessToken: "new-session-token"}
			if err := auth.WriteSession(layout.SessionFile, session); err != nil {
				t.Fatal(err)
			}
			state, err := auth.New(auth.Options{HTTPClient: client, ValidateEndpoint: server.URL + "/validate"})
			if err != nil {
				t.Fatal(err)
			}
			imported, err := importDefaultSession(context.Background(), layout.SessionFile, state, slog.New(slog.DiscardHandler))
			if (err == nil) != test.valid || imported != test.valid {
				t.Fatalf("导入结果不匹配: imported=%v err=%v", imported, err)
			}
			if test.valid {
				if _, err := os.Stat(layout.SessionFile); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("成功导入后没有消耗默认交换文件")
				}
				if state.Snapshot().UserID != 42 {
					t.Fatal("自动导入没有保留校验后的账号")
				}
			} else {
				after, readErr := os.ReadFile(layout.CookiesFile)
				if readErr != nil || !bytes.Equal(before, after) {
					t.Fatal("失败导入改动了原有 cookie")
				}
				if _, err := os.Stat(layout.SessionFile); err != nil {
					t.Fatal("失败导入丢失了授权文件")
				}
			}
		})
	}
}

func TestDefaultSessionPreservesExternalReplacement(t *testing.T) {
	for name, write := range map[string]func(string, auth.Session) error{
		"替换文件": auth.WriteSession,
		"原地改写": func(path string, session auth.Session) error {
			data, err := json.Marshal(session)
			if err != nil {
				return err
			}
			return os.WriteFile(path, data, 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) { testDefaultSessionPreservesExternalReplacement(t, write) })
	}
}

func testDefaultSessionPreservesExternalReplacement(t *testing.T, write func(string, auth.Session) error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), runtime.SessionFileName)
	old := auth.Session{Version: auth.SessionVersion, ClientID: httpclient.AndroidAppClient.ClientID, AccessToken: "old-session-token"}
	newer := old
	newer.AccessToken = "replacement-session-token"
	if err := auth.WriteSession(path, old); err != nil {
		t.Fatal(err)
	}
	imported, err := importDefaultSession(context.Background(), path, sessionImportFunc(func(_ context.Context, session auth.Session) error {
		if session != old {
			t.Error("没有读取原会话")
		}
		return write(path, newer)
	}), slog.New(slog.DiscardHandler))
	if err != nil || !imported {
		t.Fatalf("导入失败: %v", err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal("误删了外部替换的新会话")
	}
	actual, readErr := auth.ReadSession(file)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || actual != newer {
		t.Fatal("新上传的会话未保留")
	}
}

func TestDefaultSessionRespectsExportLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), runtime.SessionFileName)
	session := auth.Session{Version: auth.SessionVersion, ClientID: httpclient.AndroidAppClient.ClientID, AccessToken: "token"}
	if err := auth.WriteSession(path, session); err != nil {
		t.Fatal(err)
	}
	lock, err := runtime.AcquireSessionLock(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err = importDefaultSession(ctx, path, sessionImportFunc(func(context.Context, auth.Session) error { t.Error("绕过正在导出的会话锁"); return nil }), slog.New(slog.DiscardHandler))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("会话锁未遵守取消: %v", err)
	}
}

func TestServerInstanceLockPrecedesDefaultSessionImport(t *testing.T) {
	layout, err := runtime.ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	lock, err := runtime.AcquireInstanceLock(layout.LockFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := os.WriteFile(layout.SessionFile, []byte("invalid session"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"-runtime-dir", layout.RootDir}); code != 3 {
		t.Fatalf("已有服务运行时应先拒绝启动: %d", code)
	}
	if _, err := os.Stat(layout.SessionFile + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("持实例锁前触发了自动导入")
	}
}
