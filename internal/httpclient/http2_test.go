package httpclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/config"
)

// droppableConn 模拟会被中途静默丢弃的连接：drop 之后写入照常成功但不再送达，也收不到断开通知
type droppableConn struct {
	net.Conn
	dropped atomic.Bool
}

func (c *droppableConn) Write(data []byte) (int, error) {
	if c.dropped.Load() {
		return len(data), nil
	}
	return c.Conn.Write(data)
}

type pipeListener struct {
	conns chan net.Conn
	done  <-chan struct{}
}

func (l pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l pipeListener) Close() error   { return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// newHTTP2Client 返回经内存连接访问 HTTP/2 服务端的客户端，drop 使当前连接静默失效，之后的新连接正常
func newHTTP2Client(t *testing.T, proxy string, handler http.HandlerFunc) (client *Client, drop func()) {
	t.Helper()

	listener := pipeListener{conns: make(chan net.Conn), done: t.Context().Done()}
	server := &httptest.Server{Listener: listener, EnableHTTP2: true, Config: &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor != 2 {
				t.Errorf("应使用 HTTP/2，实际为 %s", r.Proto)
			}
			handler(w, r)
		}),
	}}
	server.StartTLS()
	t.Cleanup(server.Close)

	client, err := New(Options{Settings: config.Settings{ConnectionQuality: 1, Proxy: proxy}})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	var current atomic.Pointer[droppableConn]
	transport := client.httpClient.Transport.(*http.Transport)
	transport.TLSClientConfig = &tls.Config{RootCAs: x509.NewCertPool()}
	transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		go func() {
			if proxy != "" {
				request, err := http.ReadRequest(bufio.NewReader(serverConn))
				if err != nil || request.Method != http.MethodConnect {
					t.Errorf("应先向代理发出 CONNECT，实际为 %+v, %v", request, err)
				}
				_, _ = io.WriteString(serverConn, "HTTP/1.1 200 OK\r\n\r\n")
			}
			listener.conns <- serverConn
		}()
		conn := &droppableConn{Conn: clientConn}
		current.Store(conn)
		return conn, nil
	}
	return client, func() { current.Load().dropped.Store(true) }
}

func TestClientReplacesSilentlyDroppedHTTP2Connection(t *testing.T) {
	t.Parallel()
	for name, proxy := range map[string]string{"direct": "", "through proxy": "http://proxy.example:8080"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client, drop := newHTTP2Client(t, proxy, func(http.ResponseWriter, *http.Request) {})
				request := Request{URL: "https://127.0.0.1/", MaxAttempts: 2}
				if _, err := client.Do(t.Context(), request); err != nil {
					t.Fatalf("连接正常时请求应成功: %v", err)
				}
				drop()
				if _, err := client.Do(t.Context(), request); err != nil {
					t.Fatalf("连接静默失效后重试应换用新连接: %v", err)
				}
			})
		})
	}
}

func TestClientWaitsForSlowHTTP2Response(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		client, _ := newHTTP2Client(t, "", func(http.ResponseWriter, *http.Request) {
			attempts.Add(1)
			time.Sleep(9 * time.Second)
		})
		if _, err := client.Do(t.Context(), Request{URL: "https://127.0.0.1/"}); err != nil {
			t.Fatalf("请求超时之前返回的响应应成功: %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("响应慢但连接正常时不应重试，实际请求 %d 次", attempts.Load())
		}
	})
}
