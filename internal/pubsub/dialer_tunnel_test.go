package pubsub

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

// serveRawProxy 对第一个 CONNECT 请求原样回复 reply 并结束发送，返回客户端关闭连接的信号
func serveRawProxy(t *testing.T, reply string) (string, <-chan struct{}) {
	t.Helper()
	listener := listenLocal(t)
	closed := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		_, _ = io.WriteString(conn, reply)
		_ = conn.(*net.TCPConn).CloseWrite()
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()
	return listener.Addr().String(), closed
}

func TestDialerReportsUnusableProxyReply(t *testing.T) {
	// 不并行运行，避免其他测试引起的垃圾回收关闭泄漏的连接
	for name, test := range map[string]struct {
		reply string
		want  string
	}{
		"要求账号密码":     {reply: "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n", want: "代理拒绝连接: HTTP 407"},
		"没有原因短语":     {reply: "HTTP/1.1 502\r\n\r\n", want: "代理拒绝连接: HTTP 502"},
		"不是 200 的成功": {reply: "HTTP/1.1 204 No Content\r\n\r\n", want: "代理拒绝连接: HTTP 204"},
		"状态行不完整":     {reply: "HTTP/1.1 200", want: "代理"},
		"头部不完整":      {reply: "HTTP/1.1 200 OK\r\nVia: proxy\r\n", want: "代理"},
		"不是 HTTP":    {reply: "SSH-2.0-server\r\n\r\n", want: "代理"},
		"没有回复就断开":    {reply: "", want: "代理"},
		"应答头过长":      {reply: "HTTP/1.1 200 OK\r\nVia: " + strings.Repeat("a", 2*http.DefaultMaxHeaderBytes) + "\r\n\r\n", want: "代理"},
		"应答后带有多余数据":  {reply: "HTTP/1.1 200 OK\r\n\r\nextra", want: "代理"},
	} {
		t.Run(name, func(t *testing.T) {
			address, closed := serveRawProxy(t, test.reply)
			dialer := newDialerTrusting(t, "http://"+proxyUser+":secret@"+address, nil)
			_, _, err := dialer.DialContext(t.Context(), "wss://"+proxiedHost, nil)
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("应说明代理的问题且不含密码，实际为 %v", err)
			}
			awaitSignal(t, closed, "失败后没有关闭与代理的连接")
		})
	}
}

func TestDialerReportsUnreachableProxy(t *testing.T) {
	t.Parallel()
	listener := listenLocal(t)
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	_, _, err := newDialerTrusting(t, "http://"+address, nil).DialContext(t.Context(), "wss://"+proxiedHost, nil)
	if err == nil || !strings.Contains(err.Error(), "连接代理失败") {
		t.Fatalf("应说明连不上的是代理，实际为 %v", err)
	}
}
