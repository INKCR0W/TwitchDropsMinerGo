package pubsub

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/i18n"
)

type gorillaDialer struct {
	dialer websocket.Dialer
	proxy  func(*http.Request) (*url.URL, error)
}

type gorillaConnection struct {
	conn *websocket.Conn
}

func newGorillaDialer(proxyURL string) (Dialer, error) {
	proxy, err := config.ParseProxyURL(proxyURL)
	if err != nil {
		return nil, i18n.Error("pubsub.parse_proxy_failed", "error", err)
	}

	dialer := &gorillaDialer{dialer: *websocket.DefaultDialer, proxy: websocket.DefaultDialer.Proxy}
	dialer.dialer.TLSClientConfig = &tls.Config{}
	if proxy != nil {
		dialer.proxy = http.ProxyURL(proxy)
	}
	return dialer, nil
}

// DialContext 在 ctx 取消时立即结束，成功返回的连接不再受 ctx 影响
func (d *gorillaDialer) DialContext(ctx context.Context, endpoint string, headers http.Header) (Connection, *http.Response, error) {
	proxy, err := d.proxyFor(endpoint)
	if err != nil {
		return nil, nil, err
	}

	release := func() bool { return true }
	connect := func(handshakeCtx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(handshakeCtx, network, address)
		if err != nil {
			return nil, err
		}
		// 等待应答的读取不看 ctx，只能靠关闭底层连接中断；handshakeCtx 在拨号成功返回时也会取消，不能监听它
		release = context.AfterFunc(ctx, func() { _ = conn.Close() })
		return conn, nil
	}

	dialer := d.dialer
	dialer.Proxy, dialer.NetDialContext = nil, connect
	switch {
	case proxy == nil:
	case proxy.Scheme == "http" || proxy.Scheme == "https":
		dialer.NetDialContext = func(handshakeCtx context.Context, network, target string) (net.Conn, error) {
			conn, err := connect(handshakeCtx, network, proxyAddress(proxy))
			if err != nil {
				return nil, i18n.Error("pubsub.connect_proxy_failed", "error", err)
			}
			return d.openTunnel(handshakeCtx, conn, proxy, target)
		}
	default:
		dialer.Proxy = http.ProxyURL(gorillaProxyURL(proxy))
	}

	conn, response, err := dialer.DialContext(ctx, endpoint, headers)
	if !release() {
		return nil, response, ctx.Err()
	}
	if err != nil {
		return nil, response, err
	}

	return &gorillaConnection{conn: conn}, response, nil
}

func (d *gorillaDialer) proxyFor(endpoint string) (*url.URL, error) {
	// 环境变量代理只认 http 和 https 请求
	request, err := http.NewRequest(http.MethodGet, "http"+strings.TrimPrefix(endpoint, "ws"), nil)
	if err != nil {
		return nil, err
	}
	return d.proxy(request)
}

func (c *gorillaConnection) ReadMessage() (int, []byte, error) {
	return c.conn.ReadMessage()
}

func (c *gorillaConnection) WriteJSON(value any) error {
	return c.conn.WriteJSON(value)
}

func (c *gorillaConnection) Close() error {
	return c.conn.Close()
}

func (c *gorillaConnection) SetReadDeadline(deadline time.Time) error {
	return c.conn.SetReadDeadline(deadline)
}

func (c *gorillaConnection) SetWriteDeadline(deadline time.Time) error {
	return c.conn.SetWriteDeadline(deadline)
}
