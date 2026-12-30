package pubsub

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/url"

	"twitchdropsminergo/internal/i18n"
)

var defaultProxyPorts = map[string]string{
	"http":    "80",
	"https":   "443",
	"socks5":  "1080",
	"socks5h": "1080",
}

func proxyAddress(proxy *url.URL) string {
	return net.JoinHostPort(proxy.Hostname(), cmp.Or(proxy.Port(), defaultProxyPorts[proxy.Scheme]))
}

// gorillaProxyURL 换算成 gorilla 支持的写法，它的 socks5 总是把域名交给代理解析
func gorillaProxyURL(proxy *url.URL) *url.URL {
	converted := *proxy
	converted.Host = proxyAddress(proxy)
	if proxy.Scheme == "socks5h" {
		converted.Scheme = "socks5"
	}
	return &converted
}

// openTunnel 在与代理的连接上建立到 target 的隧道，失败时关闭 conn
func (d *gorillaDialer) openTunnel(ctx context.Context, conn net.Conn, proxy *url.URL, target string) (net.Conn, error) {
	if proxy.Scheme == "https" {
		tlsConfig := d.dialer.TLSClientConfig.Clone()
		tlsConfig.ServerName = proxy.Hostname()
		secured := tls.Client(conn, tlsConfig)
		if err := secured.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, i18n.Error("pubsub.proxy_tls_failed", "error", err)
		}
		conn = secured
	}
	if err := requestTunnel(ctx, conn, proxy.User, target); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func requestTunnel(ctx context.Context, conn net.Conn, user *url.Userinfo, target string) error {
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return i18n.Error("pubsub.set_proxy_deadline_failed", "error", err)
		}
	}

	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	if user != nil {
		password, _ := user.Password()
		credential := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + password))
		request.Header.Set("Proxy-Authorization", "Basic "+credential)
	}
	if err := request.Write(conn); err != nil {
		return i18n.Error("pubsub.write_proxy_request_failed", "error", err)
	}

	reader := bufio.NewReader(io.LimitReader(conn, http.DefaultMaxHeaderBytes))
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return i18n.Error("pubsub.read_proxy_response_failed", "error", err)
	}
	if response.StatusCode != http.StatusOK {
		return i18n.Error("pubsub.proxy_refused", "status", response.StatusCode)
	}
	// 客户端还没发送数据，服务器不会先发；留在 reader 里的内容不会进入隧道，不能忽略
	if reader.Buffered() > 0 {
		return i18n.Error("pubsub.proxy_sent_extra_data")
	}
	return nil
}
