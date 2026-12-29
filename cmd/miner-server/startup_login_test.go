package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/storage/storagetest"
)

func TestStartupLoginDoesNotContinueAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := ensureStartupLogin(ctx, true, func(context.Context) error {
		cancel()
		return auth.ErrLoginRequired
	}, func(context.Context) error {
		t.Fatal("cancelled startup asked for browser login")
		return nil
	}, logger)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("startup cancellation lost")
	}
}

func TestStartupLoginPreservesBackgroundAndTransientErrorBehavior(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, test := range []struct {
		name        string
		interactive bool
		validateErr error
		validates   bool
		logins      bool
	}{
		{"background", false, auth.ErrLoginRequired, false, false},
		{"valid cookie", true, nil, true, false},
		{"missing login", true, auth.ErrLoginRequired, true, true},
		{"transient network", true, errors.New("network unavailable"), true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			validated, loggedIn := false, false
			err := ensureStartupLogin(context.Background(), test.interactive, func(context.Context) error {
				validated = true
				return test.validateErr
			}, func(context.Context) error {
				loggedIn = true
				return nil
			}, logger)
			if err != nil || validated != test.validates || loggedIn != test.logins {
				t.Fatal("startup login changed background or retry behavior")
			}
		})
	}
}

func TestBackgroundStartupUsesSavedLoginWhenDiskIsNotWritable(t *testing.T) {
	layout := newLayout(t)
	saveLoginCookie(t, layout, "saved-token")
	unblock := storagetest.BlockSaves(t, layout.CookiesFile)
	synctest.Test(t, func(t *testing.T) {
		validate := validateEndpoint(t, func(string) int { return http.StatusOK })
		serveTwitch(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				http.SetCookie(w, &http.Cookie{Name: "unique_id", Value: "device", Path: "/"})
				return
			}
			validate(w, r)
		})
		application, logger := newStartupApplication(t)
		state, client, err := newAuthState(layout, config.DefaultSettings(), logger)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			unblock()
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		}()

		start := time.Now()
		if err := waitForAuthentication(t.Context(), state.Validate, application, logger); err != nil {
			t.Fatalf("写不进磁盘时仍应能用已保存的登录启动: %v", err)
		}
		if waited := time.Since(start); waited != 0 || state.Snapshot().UserID != 42 {
			t.Fatalf("应直接启动: waited=%s user=%d", waited, state.Snapshot().UserID)
		}
	})
}
