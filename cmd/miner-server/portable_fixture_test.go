package main

import (
	"bytes"
	"fmt"
	"log/slog"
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

type portableFixture struct {
	layout      runtime.Layout
	state       *portableAuthState
	client      *httpclient.Client
	address     *url.URL
	logs        bytes.Buffer
	oldStatus   atomic.Int32
	newStatus   atomic.Int32
	newUserID   atomic.Int64
	oldCalls    atomic.Int32
	newCalls    atomic.Int32
	deviceCalls atomic.Int32

	stallValidation atomic.Bool // 校验请求一直不响应
	stalled         chan struct{}
}

func (f *portableFixture) waitForStalledValidation(t *testing.T) {
	t.Helper()
	select {
	case <-f.stalled:
	case <-time.After(5 * time.Second):
		t.Fatal("校验请求未到达服务端")
	}
}

func newPortableFixture(t *testing.T, cookie string) *portableFixture {
	t.Helper()
	f := &portableFixture{stalled: make(chan struct{}, 1)}
	var err error
	f.layout, err = runtime.ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	f.oldStatus.Store(http.StatusOK)
	f.newStatus.Store(http.StatusOK)
	f.newUserID.Store(42)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			f.deviceCalls.Add(1)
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
		status, user := int(f.oldStatus.Load()), "7"
		switch r.Header.Get("Authorization") {
		case "OAuth old-token":
			f.oldCalls.Add(1)
		case "OAuth new-token":
			f.newCalls.Add(1)
			status, user = int(f.newStatus.Load()), fmt.Sprint(f.newUserID.Load())
		default:
			t.Error("意外的令牌校验")
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"client_id":%q,"user_id":%q}`, httpclient.AndroidAppClient.ClientID, user)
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
	if cookie != "" {
		f.client.CookieJar().SetCookies(f.address, []*http.Cookie{
			{Name: "auth-token", Value: cookie, Path: "/"},
			{Name: "persistent", Value: "7", Path: "/"},
		})
	}
	if err := f.client.CookieJar().Save(); err != nil {
		t.Fatal(err)
	}
	base, err := auth.New(auth.Options{HTTPClient: f.client, ClientInfo: info, ValidateEndpoint: server.URL + "/validate"})
	if err != nil {
		t.Fatal(err)
	}
	f.state = &portableAuthState{State: base, sessionFile: f.layout.SessionFile, logger: slog.New(slog.NewTextHandler(&f.logs, nil))}
	return f
}

func writePortableSession(t *testing.T, path string) {
	t.Helper()
	if err := auth.WriteSession(path, auth.Session{Version: auth.SessionVersion, ClientID: httpclient.AndroidAppClient.ClientID, AccessToken: "new-token"}); err != nil {
		t.Fatal(err)
	}
}
