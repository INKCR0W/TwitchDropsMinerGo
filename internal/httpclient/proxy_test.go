package httpclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
)

func TestClientUsesConfiguredProxy(t *testing.T) {
	t.Parallel()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, "direct")
	}))
	defer target.Close()

	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		_, _ = io.WriteString(w, "proxied")
	}))
	defer proxy.Close()

	client, err := New(Options{
		Settings: config.Settings{
			ConnectionQuality: 1,
			Proxy:             proxy.URL,
		},
		CookiesPath: filepath.Join(t.TempDir(), "cookies.json"),
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	response, err := client.Do(context.Background(), Request{
		Method: http.MethodGet,
		URL:    target.URL,
	})
	if err != nil {
		t.Fatalf("Do 返回错误: %v", err)
	}

	if response.Text() != "proxied" {
		t.Fatalf("期望命中代理响应，实际为 %q", response.Text())
	}
	if proxyHits.Load() == 0 {
		t.Fatal("期望代理收到请求")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("目标服务不应直接收到请求，实际为 %d", targetHits.Load())
	}
}

func TestNewRejectsUnsupportedProxy(t *testing.T) {
	t.Parallel()
	for _, proxy := range []string{"ftp://proxy.example:8080", "socks4://proxy.example:1080"} {
		t.Run(proxy, func(t *testing.T) {
			if _, err := New(Options{Settings: config.Settings{Proxy: proxy}}); err == nil {
				t.Fatal("New accepted unsupported proxy")
			}
		})
	}
}

func TestNewConfiguresSupportedProxySchemes(t *testing.T) {
	t.Parallel()
	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			raw := "  " + strings.ToUpper(scheme) + "://proxy-user:proxy-secret@proxy.example:8080  "
			client, err := New(Options{Settings: config.Settings{Proxy: raw}})
			if err != nil {
				t.Fatal(err)
			}
			transport := client.httpClient.Transport.(*http.Transport)
			request, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := transport.Proxy(request)
			if err != nil {
				t.Fatal(err)
			}
			password, hasPassword := parsed.User.Password()
			if parsed.Scheme != scheme || parsed.Host != "proxy.example:8080" || parsed.User.Username() != "proxy-user" || !hasPassword || password != "proxy-secret" {
				t.Fatal("New did not preserve configured proxy")
			}
			if client.httpClient.Timeout != 10*time.Second {
				t.Fatal("zero connection quality should remain supported")
			}
		})
	}
}

func TestNewRejectsInvalidProxyBeforeCookieIO(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"ftp://proxy-user:proxy-secret@proxy.example",
		"//proxy-user:proxy-secret@proxy.example",
		"http://proxy-user:proxy-secret@",
		"http://proxy-user:proxy-secret@[invalid",
		"http://proxy-user:proxy-secret%zz@proxy.example",
		"http://proxy-user:proxy-secret[broken@proxy.example",
	} {
		_, err := New(Options{Settings: config.Settings{Proxy: raw}, CookiesPath: t.TempDir()})
		if err == nil {
			t.Fatal("New accepted invalid proxy")
		}
		if !strings.Contains(err.Error(), "代理") {
			t.Fatalf("cookie I/O preceded proxy validation: %v", err)
		}
		if strings.Contains(err.Error(), "proxy-user") || strings.Contains(err.Error(), "proxy-secret") || strings.Contains(err.Error(), raw) {
			t.Fatal("New error leaked proxy credentials")
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) || wrapsError(err) {
			t.Fatal("New retained unsafe parse cause")
		}
	}
}

func wrapsError(err error) bool {
	joined, ok := err.(interface{ Unwrap() []error })
	return errors.Unwrap(err) != nil || ok && len(joined.Unwrap()) > 0
}

func TestNewEmptyProxyInheritsDefaultProxy(t *testing.T) {
	// 不并行运行，避免替换默认 Transport 影响其他测试
	original := http.DefaultTransport
	inherited := original.(*http.Transport).Clone()
	sentinel, err := url.Parse("http://environment-proxy.example:8080")
	if err != nil {
		t.Fatal(err)
	}
	inherited.Proxy = http.ProxyURL(sentinel)
	http.DefaultTransport = inherited
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, raw := range []string{"", " \t\n"} {
		client, err := New(Options{Settings: config.Settings{Proxy: raw}})
		if err != nil {
			t.Fatal(err)
		}
		transport := client.httpClient.Transport.(*http.Transport)
		if transport.Proxy == nil {
			t.Fatal("empty proxy cleared inherited proxy behavior")
		}
		request, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := transport.Proxy(request)
		if err != nil || got != sentinel {
			t.Fatalf("inherited proxy was replaced: %v", err)
		}
	}
}
