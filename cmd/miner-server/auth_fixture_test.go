package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/runtime"
)

type authFixture struct {
	layout         runtime.Layout
	state          *auth.State
	client         *httpclient.Client
	address        *url.URL
	validateStatus atomic.Int32
	validations    atomic.Int32

	stallValidation atomic.Bool // 校验请求一直不响应
	stalled         chan struct{}
}

func (f *authFixture) waitForStalledValidation(t *testing.T) {
	t.Helper()
	select {
	case <-f.stalled:
	case <-time.After(5 * time.Second):
		t.Fatal("校验请求未到达服务端")
	}
}

func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	f := &authFixture{stalled: make(chan struct{}, 1)}
	var err error
	f.layout, err = runtime.ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	f.validateStatus.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.SetCookie(w, &http.Cookie{Name: "unique_id", Value: "device", Path: "/"})
			return
		}
		if r.URL.Path != "/validate" {
			t.Error("意外的认证请求")
			w.WriteHeader(404)
			return
		}
		if f.stallValidation.Load() {
			f.stalled <- struct{}{}
			<-r.Context().Done()
			return
		}
		if r.Header.Get("Authorization") != "OAuth token" {
			t.Error("意外的令牌校验")
			w.WriteHeader(401)
			return
		}
		f.validations.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(f.validateStatus.Load()))
		_, _ = fmt.Fprintf(w, `{"client_id":%q,"user_id":"7"}`, httpclient.AndroidAppClient.ClientID)
	}))
	t.Cleanup(server.Close)
	info := httpclient.AndroidAppClient
	info.ClientURL = server.URL
	f.client, err = httpclient.New(httpclient.Options{Settings: config.DefaultSettings(), CookiesPath: f.layout.CookiesFile, ClientInfo: info, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.client.Close(); err != nil {
			t.Error(err)
		}
	})
	f.address, err = url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.client.CookieJar().SetCookies(f.address, []*http.Cookie{
		{Name: "auth-token", Value: "token", Path: "/"},
		{Name: "persistent", Value: "7", Path: "/"},
	})
	if err := f.client.CookieJar().Save(); err != nil {
		t.Fatal(err)
	}
	f.state, err = auth.New(auth.Options{HTTPClient: f.client, ClientInfo: info, ValidateEndpoint: server.URL + "/validate"})
	if err != nil {
		t.Fatal(err)
	}
	return f
}
