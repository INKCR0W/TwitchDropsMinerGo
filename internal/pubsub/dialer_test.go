package pubsub

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestManagerDialsThroughConfiguredProxy(t *testing.T) {
	t.Parallel()

	proxy, requests := newRefusingProxy(t)
	requireDialThroughProxy(t, proxy.String(), requests)
}

func TestManagerWithoutProxyInheritsDefaultDialer(t *testing.T) {
	// 不并行运行，避免替换默认 Dialer 影响其他测试
	original := websocket.DefaultDialer
	t.Cleanup(func() { websocket.DefaultDialer = original })
	proxy, requests := newRefusingProxy(t)
	inherited := *original
	inherited.Proxy = http.ProxyURL(proxy)
	websocket.DefaultDialer = &inherited

	for _, raw := range []string{"", " \t\n"} {
		requireDialThroughProxy(t, raw, requests)
	}
}

func newRefusingProxy(t *testing.T) (*url.URL, <-chan string) {
	t.Helper()
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.Host + r.Header.Get("Proxy-Authorization")
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return address, requests
}

func requireDialThroughProxy(t *testing.T, proxyURL string, requests <-chan string) {
	t.Helper()
	manager := newTestManager(t, Options{Auth: &stubAuthState{}, ProxyURL: proxyURL})
	if _, _, err := manager.dialer.DialContext(t.Context(), "wss://pubsub.invalid/v1", nil); err == nil {
		t.Fatal("代理拒绝连接时拨号应失败")
	}
	select {
	case got := <-requests:
		if got != "CONNECT pubsub.invalid:443" {
			t.Fatalf("代理收到的请求不符: %q", got)
		}
	default:
		t.Fatalf("代理配置 %q 下拨号没有经过代理", proxyURL)
	}
}

var proxySchemes = []string{"http", "https", "socks5", "socks5h"}

func TestDialerConnectsThroughConfiguredProxy(t *testing.T) {
	t.Parallel()

	for _, scheme := range proxySchemes {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			server := newProxiedServer(t, echoMessages)
			requireUsableConnections(t, newDialerTrusting(t, server.startProxy(t, scheme).String(), server.roots))
		})
	}
}

func TestDialerSendsProxyUserWithoutPassword(t *testing.T) {
	t.Parallel()

	for _, scheme := range proxySchemes {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			server := newProxiedServer(t, echoMessages)
			server.password = ""
			proxy := server.startProxy(t, scheme)
			proxy.User = url.User(proxyUser)
			requireUsableConnections(t, newDialerTrusting(t, proxy.String(), server.roots))
		})
	}
}

func TestDialerConnectsThroughEnvironmentProxy(t *testing.T) {
	const childMarker = "PUBSUB_TEST_ENVIRONMENT_PROXY"
	for _, scheme := range proxySchemes {
		t.Run(scheme, func(t *testing.T) {
			// 标准库在进程内只读取一次代理环境变量，每种协议要用新的进程
			if os.Getenv(childMarker) == "" {
				child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDialerConnectsThroughEnvironmentProxy$/^"+scheme+"$")
				child.Env = append(os.Environ(), childMarker+"=1")
				if output, err := child.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, output)
				}
				return
			}
			server := newProxiedServer(t, echoMessages)
			t.Setenv("HTTPS_PROXY", server.startProxy(t, scheme).String())
			requireUsableConnections(t, newDialerTrusting(t, "", server.roots))
		})
	}
}

// requireUsableConnections 确认能反复连上，并且拨号用的 ctx 结束后连接仍能收发
func requireUsableConnections(t *testing.T, dialer Dialer) {
	t.Helper()
	const connections, messages = 2, 50
	for range connections {
		ctx, cancel := context.WithCancel(t.Context())
		conn, _, err := dialer.DialContext(ctx, "wss://"+proxiedHost+"/v1", nil)
		cancel()
		if err != nil {
			t.Fatalf("应能经代理连上: %v", err)
		}
		for range messages {
			if err := conn.WriteJSON("ping"); err != nil {
				t.Fatalf("发送失败: %v", err)
			}
			if _, payload, err := conn.ReadMessage(); err != nil || strings.TrimSpace(string(payload)) != `"ping"` {
				t.Fatalf("接收失败: %q %v", payload, err)
			}
		}
		_ = conn.Close()
	}
}

func TestDialerReportsProxyRejectionWithoutCredentials(t *testing.T) {
	t.Parallel()

	const wrongPassword = "wrong-secret"
	for _, scheme := range proxySchemes {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			server := newProxiedServer(t, echoMessages)
			proxy := server.startProxy(t, scheme)
			proxy.User = url.UserPassword(proxyUser, wrongPassword)
			_, _, err := newDialerTrusting(t, proxy.String(), server.roots).DialContext(t.Context(), "wss://"+proxiedHost, nil)
			if err == nil {
				t.Fatal("密码错误时不应连上")
			}
			if strings.Contains(err.Error(), wrongPassword) {
				t.Fatal("错误包含代理密码")
			}
		})
	}
}

func TestDialerRejectsUntrustedProxyCertificate(t *testing.T) {
	// 不并行运行，避免其他测试引起的垃圾回收关闭泄漏的连接
	proxy := newStalledPeer(t, true)
	dialer := newDialerTrusting(t, "https://"+proxy.address, x509.NewCertPool())
	_, _, err := dialer.DialContext(t.Context(), "wss://"+proxiedHost, nil)
	if _, untrusted := errors.AsType[x509.UnknownAuthorityError](err); !untrusted || !strings.Contains(err.Error(), "代理") {
		t.Fatalf("应说明代理证书不可信，实际为 %v", err)
	}
	awaitSignal(t, proxy.closed, "失败后没有关闭与代理的连接")
}

func TestInvalidProxyIsReportedWithoutCredentials(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"http://user:secret%zz@127.0.0.1:1", "ftp://user:secret@127.0.0.1:1"} {
		_, err := NewManager(Options{Auth: &stubAuthState{}, ProxyURL: raw})
		if err == nil {
			t.Fatal("无效的代理地址应报错")
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatal("错误包含代理密码")
		}
	}
}

func TestProxyAddressUsesDefaultPortOfScheme(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"http://proxy.invalid":       "proxy.invalid:80",
		"https://proxy.invalid":      "proxy.invalid:443",
		"https://[::1]":              "[::1]:443",
		"https://proxy.invalid:8443": "proxy.invalid:8443",
		"socks5://proxy.invalid":     "proxy.invalid:1080",
		"socks5h://proxy.invalid":    "proxy.invalid:1080",
	} {
		proxy, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := proxyAddress(proxy); got != want {
			t.Errorf("%s 应连接 %s，实际为 %s", raw, want, got)
		}
	}
}

func TestSOCKSProxyIsConvertedForGorilla(t *testing.T) {
	t.Parallel()

	const raw = "socks5h://user:pass@proxy.invalid"
	proxy, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := gorillaProxyURL(proxy).String(); got != "socks5://user:pass@proxy.invalid:1080" {
		t.Errorf("换算结果不符: %s", got)
	}
	if proxy.String() != raw {
		t.Errorf("换算改动了原来的地址: %s", proxy)
	}
}
