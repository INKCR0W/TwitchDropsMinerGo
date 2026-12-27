package pubsub

import (
	"net/http"
	"net/http/httptest"
	"net/url"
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
		requests <- r.Method + " " + r.Host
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
