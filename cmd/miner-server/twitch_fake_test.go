package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/runtime"
)

// replaceTwitchNetwork 让 HTTPS 请求改走 dial，不经过系统代理，前提是 httpclient 克隆 http.DefaultTransport
// 修改全局状态，不能与其他测试并行
func replaceTwitchNetwork(t *testing.T, dial func() (net.Conn, error)) {
	t.Helper()
	original := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return dial() },
	}
	t.Cleanup(func() { http.DefaultTransport = original })
}

func refuseTwitchConnections(t *testing.T) {
	t.Helper()
	replaceTwitchNetwork(t, func() (net.Conn, error) { return nil, errors.New("代理拒绝连接") })
}

// serveTwitch 用内存连接接入 handler，不占端口，可以在 synctest 中使用
func serveTwitch(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	listener := pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: handler}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = server.Close()
		<-served
	})
	replaceTwitchNetwork(t, listener.dial)
}

// validateEndpoint 模拟校验端点：不带凭据时返回 401，否则由 reply 决定状态码
func validateEndpoint(t *testing.T, reply func(token string) int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "id.twitch.tv" || r.URL.Path != "/oauth2/validate" {
			t.Errorf("意外的请求: %s%s", r.Host, r.URL.Path)
		}
		status := http.StatusUnauthorized
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "OAuth "); ok {
			status = reply(token)
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"client_id":%q,"user_id":"42"}`, httpclient.AndroidAppClient.ClientID)
	}
}

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func (l pipeListener) dial() (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l pipeListener) Close() error {
	close(l.closed)
	return nil
}

func (pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func newLayout(t *testing.T) runtime.Layout {
	t.Helper()
	layout, err := runtime.ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	return layout
}

func openCookies(t *testing.T, layout runtime.Layout) (*httpclient.PersistentJar, *url.URL) {
	t.Helper()
	jar, err := httpclient.NewPersistentJar(layout.CookiesFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	address, err := url.Parse(httpclient.AndroidAppClient.ClientURL)
	if err != nil {
		t.Fatal(err)
	}
	return jar, address
}

func saveLoginCookie(t *testing.T, layout runtime.Layout, token string) {
	t.Helper()
	jar, address := openCookies(t, layout)
	jar.SetCookies(address, []*http.Cookie{{Name: "auth-token", Value: token, Path: "/"}})
	if err := jar.Save(); err != nil {
		t.Fatal(err)
	}
}

func savedLoginCookie(t *testing.T, layout runtime.Layout) string {
	t.Helper()
	jar, address := openCookies(t, layout)
	for _, cookie := range jar.Cookies(address) {
		if cookie.Name == "auth-token" {
			return cookie.Value
		}
	}
	return ""
}

// mentionsPath 忽略文本日志对反斜杠的转义
func mentionsPath(logs, path string) bool {
	return strings.Contains(strings.ReplaceAll(logs, `\\`, `\`), path)
}
