package pubsub

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

const dialWatchdog = 5 * time.Second

// stalledPeer 收到第一个字节后不再回应，设置了证书时先完成 TLS 握手
type stalledPeer struct {
	address string
	roots   *x509.CertPool
	reached chan struct{}
	closed  chan struct{}
}

func newStalledPeer(t *testing.T, secured bool) *stalledPeer {
	t.Helper()
	listener := listenLocal(t)
	peer := &stalledPeer{
		address: listener.Addr().String(),
		roots:   x509.NewCertPool(),
		reached: make(chan struct{}),
		closed:  make(chan struct{}),
	}
	tlsConfig := &tls.Config{}
	if secured {
		tlsConfig.Certificates = []tls.Certificate{newTrustedCertificate(t, peer.roots, "127.0.0.1")}
	}
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		stream := conn
		if secured {
			stream = tls.Server(conn, tlsConfig)
		}
		if _, err := stream.Read(make([]byte, 1)); err == nil {
			close(peer.reached)
		}
		_, _ = io.Copy(io.Discard, conn)
		close(peer.closed)
	}()
	return peer
}

func newDialerTrusting(t *testing.T, proxyURL string, roots *x509.CertPool) *gorillaDialer {
	t.Helper()
	manager := newTestManager(t, Options{Auth: &stubAuthState{}, ProxyURL: proxyURL})
	dialer := manager.dialer.(*gorillaDialer)
	dialer.dialer.TLSClientConfig = &tls.Config{RootCAs: roots}
	return dialer
}

func awaitSignal(t *testing.T, signal <-chan struct{}, failure string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(dialWatchdog):
		t.Fatal(failure)
	}
}

func dialInBackground(ctx context.Context, dialer Dialer, endpoint string) <-chan error {
	result := make(chan error, 1)
	go func() {
		_, _, err := dialer.DialContext(ctx, endpoint, nil)
		result <- err
	}()
	return result
}

func awaitDialError(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("对方不回应时拨号不应成功")
		}
		return err
	case <-time.After(dialWatchdog):
		t.Fatal("拨号没有及时返回")
		return nil
	}
}

var stalledStages = map[string]struct {
	secured     bool
	proxyScheme string
	endpoint    string
}{
	"与代理的 TLS 握手":  {proxyScheme: "https"},
	"http 代理的应答":   {proxyScheme: "http"},
	"https 代理的应答":  {proxyScheme: "https", secured: true},
	"socks5 代理的应答": {proxyScheme: "socks5"},
	"与服务器的 TLS 握手": {endpoint: "wss://"},
	"服务器对升级的应答":    {endpoint: "wss://", secured: true},
}

func forEachStalledStage(t *testing.T, test func(*testing.T, *stalledPeer, *gorillaDialer, string)) {
	for name, stage := range stalledStages {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			peer := newStalledPeer(t, stage.secured)
			proxy, endpoint := "", stage.endpoint+peer.address
			if stage.proxyScheme != "" {
				proxy, endpoint = stage.proxyScheme+"://"+peer.address, "wss://"+proxiedHost
			}
			test(t, peer, newDialerTrusting(t, proxy, peer.roots), endpoint)
		})
	}
}

func TestDialerStopsAtEveryStageWhenCanceled(t *testing.T) {
	t.Parallel()

	forEachStalledStage(t, func(t *testing.T, peer *stalledPeer, dialer *gorillaDialer, endpoint string) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := dialInBackground(ctx, dialer, endpoint)
		awaitSignal(t, peer.reached, "拨号没有进行到这个阶段")
		cancel()
		if err := awaitDialError(t, result); !errors.Is(err, context.Canceled) {
			t.Fatalf("取消时应返回 context.Canceled，实际为 %v", err)
		}
		awaitSignal(t, peer.closed, "取消后没有关闭连接")
	})
}

func TestDialerLimitsEveryStageByHandshakeTimeout(t *testing.T) {
	t.Parallel()

	forEachStalledStage(t, func(t *testing.T, _ *stalledPeer, dialer *gorillaDialer, endpoint string) {
		dialer.dialer.HandshakeTimeout = 50 * time.Millisecond
		err := awaitDialError(t, dialInBackground(t.Context(), dialer, endpoint))
		if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "timeout") {
			t.Fatalf("应报告超时，实际为 %v", err)
		}
	})
}

func TestDialerStopsBehindEveryProxyWhenCanceled(t *testing.T) {
	t.Parallel()

	for _, scheme := range proxySchemes {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			reached, closed := make(chan struct{}), make(chan struct{})
			server := newProxiedServer(t, func(_ http.ResponseWriter, r *http.Request) {
				close(reached)
				<-r.Context().Done()
				close(closed)
			})
			dialer := newDialerTrusting(t, server.startProxy(t, scheme).String(), server.roots)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := dialInBackground(ctx, dialer, "wss://"+proxiedHost)
			awaitSignal(t, reached, "没有经代理连到服务器")
			cancel()
			if err := awaitDialError(t, result); !errors.Is(err, context.Canceled) {
				t.Fatalf("取消时应返回 context.Canceled，实际为 %v", err)
			}
			awaitSignal(t, closed, "取消后没有关闭连接")
		})
	}
}

func TestDialerDoesNotConnectAfterCancellation(t *testing.T) {
	t.Parallel()

	listener := listenLocal(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dialer := newDialerTrusting(t, "", nil)
	if err := awaitDialError(t, dialInBackground(ctx, dialer, "ws://"+listener.Addr().String())); !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled，实际为 %v", err)
	}

	next, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	first, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	if first.RemoteAddr().String() != next.LocalAddr().String() {
		t.Fatal("取消后仍然发起了连接")
	}
}
