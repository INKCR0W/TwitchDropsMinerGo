package pubsub

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	proxiedHost   = "pubsub.invalid"
	proxyUser     = "proxy-user"
	proxyPassword = "p@ss:secret"
)

func TestMain(m *testing.M) {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		_ = os.Unsetenv(name)
		_ = os.Unsetenv(strings.ToLower(name))
	}
	os.Exit(m.Run())
}

// proxiedServer 是只能经代理访问的 PubSub 服务器，代理要求账号密码并把收下的连接直接交给服务器
type proxiedServer struct {
	roots    *x509.CertPool
	password string
	tunnel   chan net.Conn
	closed   chan struct{}
	once     sync.Once
}

func newProxiedServer(t *testing.T, handler http.HandlerFunc) *proxiedServer {
	t.Helper()
	s := &proxiedServer{roots: x509.NewCertPool(), password: proxyPassword, tunnel: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: handler, TLSConfig: &tls.Config{Certificates: []tls.Certificate{newTrustedCertificate(t, s.roots, proxiedHost)}}}
	go func() { _ = server.ServeTLS(s, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	return s
}

func (s *proxiedServer) Accept() (net.Conn, error) {
	select {
	case conn := <-s.tunnel:
		return conn, nil
	case <-s.closed:
		return nil, net.ErrClosed
	}
}

func (s *proxiedServer) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func (s *proxiedServer) Addr() net.Addr { return &net.TCPAddr{} }

// startProxy 启动一个代理并返回带账号密码的地址
func (s *proxiedServer) startProxy(t *testing.T, scheme string) *url.URL {
	t.Helper()
	proxy := &url.URL{Scheme: scheme, User: url.UserPassword(proxyUser, s.password)}
	switch scheme {
	case "http":
		server := httptest.NewServer(http.HandlerFunc(s.serveConnect))
		t.Cleanup(server.Close)
		proxy.Host = server.Listener.Addr().String()
	case "https":
		server := httptest.NewTLSServer(http.HandlerFunc(s.serveConnect))
		t.Cleanup(server.Close)
		s.roots.AddCert(server.Certificate())
		proxy.Host = server.Listener.Addr().String()
	default:
		listener := listenLocal(t)
		proxy.Host = listener.Addr().String()
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go s.serveSOCKS(conn)
			}
		}()
	}
	return proxy
}

func (s *proxiedServer) serveConnect(w http.ResponseWriter, r *http.Request) {
	credential := "Basic " + base64.StdEncoding.EncodeToString([]byte(proxyUser+":"+s.password))
	switch {
	case r.Method != http.MethodConnect || r.Host != proxiedHost+":443":
		http.Error(w, "", http.StatusBadRequest)
	case r.Header.Get("Proxy-Authorization") != credential:
		http.Error(w, "", http.StatusProxyAuthRequired)
	default:
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err == nil {
			s.tunnel <- conn
		}
	}
}

func (s *proxiedServer) serveSOCKS(conn net.Conn) {
	if err := acceptSOCKS(conn, s.password); err != nil {
		_ = conn.Close()
		return
	}
	s.tunnel <- conn
}

// acceptSOCKS 只接受带账号密码、把域名原样交给代理的请求
func acceptSOCKS(conn net.Conn, wantPassword string) error {
	readField := func() []byte {
		length := make([]byte, 1)
		_, _ = io.ReadFull(conn, length)
		field := make([]byte, length[0])
		_, _ = io.ReadFull(conn, field)
		return field
	}
	version := make([]byte, 1)
	if _, err := io.ReadFull(conn, version); err != nil {
		return err
	}
	if !bytes.Contains(readField(), []byte{2}) {
		_, _ = conn.Write([]byte{5, 0xff})
		return errors.New("客户端没有提供账号密码")
	}
	_, _ = conn.Write([]byte{5, 2})
	_, _ = io.ReadFull(conn, version)
	if user, password := readField(), readField(); string(user) != proxyUser || string(password) != wantPassword {
		_, _ = conn.Write([]byte{1, 1})
		return errors.New("账号或密码错误")
	}
	_, _ = conn.Write([]byte{1, 0})
	request := make([]byte, 4)
	_, _ = io.ReadFull(conn, request)
	if request[3] != 3 {
		return errors.New("请求里不是域名")
	}
	host, port := readField(), make([]byte, 2)
	_, _ = io.ReadFull(conn, port)
	if string(host) != proxiedHost || !bytes.Equal(port, []byte{443 >> 8, 443 & 0xff}) {
		return errors.New("请求的地址不符")
	}
	_, err := conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}

func echoMessages(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	for {
		messageType, payload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if err := conn.WriteMessage(messageType, payload); err != nil {
			return
		}
	}
}

func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func newTrustedCertificate(t *testing.T, roots *x509.CertPool, host string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{host}
	}
	encoded, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(encoded)
	if err != nil {
		t.Fatal(err)
	}
	roots.AddCert(certificate)
	return tls.Certificate{Certificate: [][]byte{encoded}, PrivateKey: key}
}
