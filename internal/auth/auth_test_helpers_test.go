package auth

import (
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/httpclient"
)

func newTestAuthHTTPClient(t *testing.T, clientInfo httpclient.ClientInfo) *httpclient.Client {
	t.Helper()

	client, err := httpclient.New(httpclient.Options{
		Settings:    config.Settings{ConnectionQuality: 1},
		CookiesPath: filepath.Join(t.TempDir(), "cookies.json"),
		ClientInfo:  clientInfo,
	})
	if err != nil {
		t.Fatalf("创建 HTTP 客户端失败: %v", err)
	}

	return client
}

func mustParseURL(t *testing.T, rawURL string) *url.URL {
	t.Helper()

	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("解析 URL 失败: %v", err)
	}

	return parsedURL
}

func writeJSON(t *testing.T, w http.ResponseWriter, statusCode int, payload any) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Fatalf("写入 JSON 响应失败: %v", err)
	}
}
