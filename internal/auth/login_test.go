package auth

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/storage/storagetest"
)

func loginTestState(t *testing.T, status int, returnedClient, userID string) (*State, string) {
	t.Helper()
	return loginTestStateReplying(t, func() int { return status }, returnedClient, userID)
}

func loginTestStateReplying(t *testing.T, reply func() int, returnedClient, userID string) (*State, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.SetCookie(w, &http.Cookie{Name: "unique_id", Value: "device-1", Path: "/"})
			w.WriteHeader(http.StatusOK)
		case "/validate":
			writeJSON(t, w, reply(), map[string]any{"client_id": returnedClient, "user_id": userID})
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	info := httpclient.AndroidAppClient
	info.ClientURL = server.URL
	path := filepath.Join(t.TempDir(), "cookies.json")
	client, err := httpclient.New(httpclient.Options{Settings: config.Settings{ConnectionQuality: 1}, CookiesPath: path, ClientInfo: info, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	state, err := New(Options{HTTPClient: client, ClientInfo: info, ValidateEndpoint: server.URL + "/validate"})
	if err != nil {
		t.Fatal(err)
	}
	return state, path
}

func TestLoginValidatesBeforeReplacingCookies(t *testing.T) {
	for _, test := range []struct {
		name         string
		status       int
		client, user string
		valid        bool
	}{
		{"valid", 200, httpclient.AndroidAppClient.ClientID, "42", true},
		{"expired", 401, "", "", false},
		{"server error", 503, "", "", false},
		{"wrong client", 200, "other-client", "42", false},
		{"invalid user", 200, httpclient.AndroidAppClient.ClientID, "not-a-user", false},
		{"zero user", 200, httpclient.AndroidAppClient.ClientID, "0", false},
		{"negative user", 200, httpclient.AndroidAppClient.ClientID, "-42", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			state, path := loginTestState(t, test.status, test.client, test.user)
			state.updatePersistentCookies("original-token", "7")
			if err := state.httpClient.CookieJar().Save(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			const token = "new-secret"
			err = state.Login(t.Context(), token)
			if (err == nil) != test.valid {
				t.Fatalf("login result: %v", err)
			}
			if errors.Is(err, ErrValidateUnavailable) != (test.status == http.StatusServiceUnavailable) {
				t.Fatalf("only a temporary failure is worth retrying: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), token) {
				t.Fatal("error exposed access token")
			}
			if test.valid {
				if state.Snapshot().UserID != 42 || state.Snapshot().AccessToken != token {
					t.Fatal("validated identity not stored")
				}
				headers, err := state.HeadersProvider(HeadersOptions{GQL: true})(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if headers.Get("Client-Id") != httpclient.AndroidAppClient.ClientID || headers.Get("Authorization") != "OAuth "+token {
					t.Fatal("GQL identity differs from the new login")
				}
			} else {
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(before) != string(after) || state.cookieValue("auth-token") != "original-token" {
					t.Fatal("failed login changed original cookie")
				}
			}
		})
	}
}

func TestLoginRestoresCookiesWhenSavingFails(t *testing.T) {
	for name, previous := range map[string]map[string]string{
		"existing login": {"auth-token": "original-token", "persistent": "7"},
		"no login":       {},
	} {
		t.Run(name, func(t *testing.T) {
			state, path := loginTestState(t, http.StatusOK, httpclient.AndroidAppClient.ClientID, "42")
			state.updatePersistentCookies(previous["auth-token"], previous["persistent"])
			if err := state.httpClient.CookieJar().Save(); err != nil {
				t.Fatal(err)
			}
			unblock := storagetest.BlockSaves(t, path)
			err := state.Login(t.Context(), "new-token")
			if !errors.Is(err, ErrLoginNotSaved) || strings.Contains(err.Error(), "new-token") {
				t.Fatalf("a save failure should be reported without credentials: %v", err)
			}
			unblock()
			if err := state.httpClient.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := httpclient.NewPersistentJar(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			saved := map[string]string{}
			for _, cookie := range reopened.Cookies(state.clientURL) {
				saved[cookie.Name] = cookie.Value
			}
			if !maps.Equal(saved, previous) {
				t.Fatalf("a login reported as not saved must not appear later: %v", saved)
			}
		})
	}
}

func TestCheckReachableAcceptsAnyConclusiveReply(t *testing.T) {
	for _, test := range []struct {
		status    int
		reachable bool
	}{
		{http.StatusUnauthorized, true},
		{http.StatusTooManyRequests, false},
	} {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			state, _ := loginTestState(t, test.status, "", "")
			err := state.CheckReachable(t.Context())
			if (err == nil) != test.reachable || errors.Is(err, ErrValidateUnavailable) == test.reachable {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestMissingOrInvalidLoginRequiresBrowserWithoutDeletingCookies(t *testing.T) {
	for _, test := range []struct {
		name, token, client string
		status              int
	}{
		{"missing", "", httpclient.AndroidAppClient.ClientID, 200},
		{"wrong client", "other-token", "other-client", 200},
		{"expired", "expired-token", "", 401},
	} {
		t.Run(test.name, func(t *testing.T) {
			state, path := loginTestState(t, test.status, test.client, "42")
			if test.token != "" {
				state.updatePersistentCookies(test.token, "7")
				if err := state.httpClient.CookieJar().Save(); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(path)
			if err := state.Validate(context.Background()); !errors.Is(err, ErrLoginRequired) {
				t.Fatalf("expected browser instruction: %v", err)
			}
			after, _ := os.ReadFile(path)
			if string(before) != string(after) || state.cookieValue("auth-token") != test.token {
				t.Fatal("login requirement changed original cookie")
			}
			if state.Headers(HeadersOptions{}).Get("X-Device-Id") != "" {
				t.Fatal("device id should not be requested before login")
			}
		})
	}
}

func TestStateValidateRestoresTokenFromCookie(t *testing.T) {
	t.Parallel()

	var homeHits atomic.Int32
	var validateHits atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			homeHits.Add(1)
			_, _ = w.Write([]byte("ok"))
		case "/oauth2/validate":
			validateHits.Add(1)
			if got := r.Header.Get("Authorization"); got != "OAuth restored-token" {
				t.Fatalf("Authorization 不匹配: %q", got)
			}
			writeJSON(t, w, http.StatusOK, map[string]any{
				"client_id": "client-restore",
				"user_id":   "77",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	clientInfo := httpclient.ClientInfo{
		ClientURL: server.URL,
		ClientID:  "client-restore",
		UserAgent: "unit-test-agent",
	}
	client := newTestAuthHTTPClient(t, clientInfo)
	client.CookieJar().SetCookies(mustParseURL(t, server.URL), []*http.Cookie{
		{Name: "auth-token", Value: "restored-token", Path: "/"},
		{Name: "unique_id", Value: "restored-device", Path: "/"},
	})

	state, err := New(Options{
		HTTPClient:       client,
		ClientInfo:       clientInfo,
		ValidateEndpoint: server.URL + "/oauth2/validate",
		SessionIDGenerator: func() (string, error) {
			return "fedcba9876543210", nil
		},
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	if err := state.Validate(context.Background()); err != nil {
		t.Fatalf("Validate 返回错误: %v", err)
	}

	snapshot := state.Snapshot()
	if snapshot.AccessToken != "restored-token" || snapshot.UserID != 77 {
		t.Fatalf("恢复的认证状态不匹配: %#v", snapshot)
	}
	headers := state.Headers(HeadersOptions{})
	if headers.Get("X-Device-Id") != "restored-device" || headers.Get("Client-Session-Id") != "fedcba9876543210" {
		t.Fatalf("恢复的请求头不匹配: %#v", headers)
	}
	if homeHits.Load() != 1 || validateHits.Load() != 1 {
		t.Fatalf("调用次数不匹配: home=%d validate=%d", homeHits.Load(), validateHits.Load())
	}
}

func TestUnavailableValidationKeepsSavedLogin(t *testing.T) {
	f := newRevalidationFixture(t)
	if err := f.state.httpClient.CookieJar().Save(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(f.cookiesPath)
	if err != nil {
		t.Fatal(err)
	}

	f.reply.Store(respondWith(http.StatusServiceUnavailable))
	if err := f.state.Validate(t.Context()); !errors.Is(err, ErrValidateUnavailable) || errors.Is(err, ErrLoginRequired) {
		t.Fatalf("暂时连不上时不应要求登录: %v", err)
	}
	if after, err := os.ReadFile(f.cookiesPath); err != nil || string(before) != string(after) {
		t.Fatalf("暂时连不上时不应改动已保存的登录: %v", err)
	}

	f.reply.Store(respondWith(http.StatusOK))
	f.mustValidate(t)
}
