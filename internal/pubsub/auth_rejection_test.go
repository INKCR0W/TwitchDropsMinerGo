package pubsub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/httpclient"
)

// revocableAuth 只在登录失效后重新校验，校验结果由 check 决定
type revocableAuth struct {
	check func() (token string, err error)

	mu                    sync.Mutex
	token                 string
	revalidationRequested bool
	checks                int
}

func (a *revocableAuth) Validate(context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.revalidationRequested {
		return nil
	}
	a.checks++
	token, err := a.check()
	if err != nil {
		return err
	}
	a.token, a.revalidationRequested = token, false
	return nil
}

func (a *revocableAuth) Snapshot() auth.Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return auth.Snapshot{AccessToken: a.token}
}

func (a *revocableAuth) RequestRevalidation() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revalidationRequested = true
}

func (a *revocableAuth) checkCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checks
}

func rejectAuth(t *testing.T, conn *fakeConn, request map[string]any) {
	t.Helper()
	conn.pushText(t, map[string]any{"type": "RESPONSE", "nonce": request["nonce"], "error": "ERR_BADAUTH"})
}

func startRejectedManager(t *testing.T, state Authenticator, clock *testClock, connections ...*fakeConn) (*fakeDialer, <-chan time.Duration) {
	t.Helper()
	dialer := &fakeDialer{connections: connections}
	delays := make(chan time.Duration, 8)
	manager := newTestManager(t, Options{
		Auth:         state,
		Dialer:       dialer,
		PingInterval: time.Hour,
		PingTimeout:  time.Hour,
		Now:          clock.now,
		Backoff:      httpclient.BackoffConfig{Base: 2, Maximum: time.Minute},
		Sleep: func(ctx context.Context, delay time.Duration) error {
			select {
			case delays <- delay:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	startBackoffTestManager(t, manager, 80)
	return dialer, delays
}

func TestRejectedLoginIsRevalidatedBeforeReconnecting(t *testing.T) {
	t.Parallel()

	state := &revocableAuth{token: "revoked"}
	state.check = func() (string, error) {
		if state.checks < 3 {
			return "", auth.ErrLoginRequired
		}
		return "renewed", nil
	}
	rejected, accepted := newFakeConn(), newFakeConn()
	dialer, _ := startRejectedManager(t, state, &testClock{}, rejected, accepted)

	rejectAuth(t, rejected, rejected.waitForType(t, "LISTEN", time.Second))
	assertAuthTokenAndNonce(t, accepted.waitForType(t, "LISTEN", time.Second), "renewed")
	if checks, dials := state.checkCount(), dialer.CallCount(); checks != 3 || dials != 2 {
		t.Fatalf("重新登录前不应连接，实际校验 %d 次、连接 %d 次", checks, dials)
	}
}

func TestRepeatedRejectionOfValidLoginBacksOff(t *testing.T) {
	t.Parallel()

	state := &revocableAuth{token: "valid", check: func() (string, error) { return "valid", nil }}
	connections := []*fakeConn{newFakeConn(), newFakeConn(), newFakeConn(), newFakeConn()}
	clock := &testClock{}
	_, delays := startRejectedManager(t, state, clock, connections...)

	for index, conn := range connections {
		listen := conn.waitForType(t, "LISTEN", time.Second)
		if checks := state.checkCount(); checks != index {
			t.Fatalf("每次被拒绝应只重新校验一次，被拒绝 %d 次后校验了 %d 次", index, checks)
		}
		clock.advance(2 * minConnectionLifetimeForBackoffReset)
		rejectAuth(t, conn, listen)
		if delay, want := <-delays, time.Second<<index; delay != want {
			t.Fatalf("第 %d 次被拒绝后应等待 %v，实际为 %v", index+1, want, delay)
		}
	}
}

func TestOnlyRejectionOfCurrentLoginRequestsRevalidation(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		action                string
		response              string
		replaced              bool
		revalidationRequested bool
	}{
		"订阅时被拒绝":     {action: "LISTEN", response: "ERR_BADAUTH", revalidationRequested: true},
		"退订时被拒绝":     {action: "UNLISTEN", response: "ERR_BADAUTH", revalidationRequested: true},
		"换新登录后才收到拒绝": {action: "LISTEN", response: "ERR_BADAUTH", replaced: true},
		"主题无效":       {action: "LISTEN", response: "ERR_BADTOPIC"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			state := &revocableAuth{token: "first"}
			shard := newShard(newTestManager(t, Options{Auth: state}), 0)
			topic := MustNewTopic(CategoryUser, TopicDrops, 81, nil)
			shard.addTopic(topic, 1)
			conn := newFakeConn()
			if err := shard.syncTopics(t.Context(), conn); err != nil {
				t.Fatal(err)
			}
			if test.action == "UNLISTEN" {
				shard.removeTopics([]string{topic.Key()})
				if err := shard.syncTopics(t.Context(), conn); err != nil {
					t.Fatal(err)
				}
			}
			nonce := conn.waitForType(t, test.action, time.Second)["nonce"].(string)
			if test.replaced {
				state.token = "second"
			}

			err := shard.resolvePending(nonce, test.response)
			if rejected := test.response == "ERR_BADAUTH"; rejected != (err != nil) {
				t.Fatalf("只有登录被拒绝时才应断开重连，实际为 %v", err)
			}
			if state.revalidationRequested != test.revalidationRequested {
				t.Fatalf("登录是否需要重新校验不符: %v", state.revalidationRequested)
			}
		})
	}
}

func TestRejectionDoesNotStopOthersWhileValidationIsUnavailable(t *testing.T) {
	t.Parallel()

	var validations atomic.Int32
	var unavailable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.SetCookie(w, &http.Cookie{Name: "unique_id", Value: "device", Path: "/"})
			return
		}
		validations.Add(1)
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, `{"client_id":%q,"user_id":"42"}`, httpclient.AndroidAppClient.ClientID)
	}))
	t.Cleanup(server.Close)
	state := newLoggedInState(t, server.URL)
	if err := state.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)

	connections := []*fakeConn{newFakeConn(), newFakeConn(), newFakeConn(), newFakeConn()}
	_, delays := startRejectedManager(t, state, &testClock{}, connections...)
	for index, conn := range connections {
		listen := conn.waitForType(t, "LISTEN", 5*time.Second)
		if err := state.Validate(t.Context()); err != nil {
			t.Fatalf("PubSub 被拒绝 %d 次后其他组件应能继续使用登录: %v", index, err)
		}
		if got := validations.Load(); got != int32(1+index) {
			t.Fatalf("每次被拒绝应只复核一次，被拒绝 %d 次后共校验了 %d 次", index, got)
		}
		rejectAuth(t, conn, listen)
		if delay, want := <-delays, time.Second<<index; delay != want {
			t.Fatalf("第 %d 次被拒绝后应等待 %v，实际为 %v", index+1, want, delay)
		}
	}
}

func newLoggedInState(t *testing.T, serverURL string) *auth.State {
	t.Helper()
	info := httpclient.AndroidAppClient
	info.ClientURL = serverURL
	client, err := httpclient.New(httpclient.Options{
		Settings: config.DefaultSettings(), CookiesPath: filepath.Join(t.TempDir(), "cookies.json"), ClientInfo: info, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	address, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	client.CookieJar().SetCookies(address, []*http.Cookie{{Name: "auth-token", Value: "token", Path: "/"}})
	state, err := auth.New(auth.Options{HTTPClient: client, ClientInfo: info, ValidateEndpoint: serverURL + "/validate"})
	if err != nil {
		t.Fatal(err)
	}
	return state
}
