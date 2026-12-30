package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
)

func TestReadManualCallbackBoundsRedirectedInput(t *testing.T) {
	for _, test := range []struct {
		name, input, want string
		fails             bool
	}{
		{"newline", "https://www.twitch.tv/#test\r\nignored", "https://www.twitch.tv/#test", false},
		{"eof", "https://www.twitch.tv/#test", "https://www.twitch.tv/#test", false},
		{"too large", strings.Repeat("x", maxManualCallbackBytes+1), "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := readManualCallback(context.Background(), strings.NewReader(test.input))
			if (err != nil) != test.fails || got != test.want {
				t.Fatal("redirected input bounds or line handling failed")
			}
		})
	}
}

func TestReadManualCallbackCancelsBlockedInput(t *testing.T) {
	input, output := io.Pipe()
	defer func() { _ = input.Close(); _ = output.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if callback, err := readManualCallback(ctx, input); !errors.Is(err, context.DeadlineExceeded) || callback != "" {
		t.Fatal("blocked input did not stop on timeout")
	}
}

func TestHiddenCallbackHandlesPasteAndControlC(t *testing.T) {
	callback, err := readHiddenCallback(strings.NewReader("https://www.twitch.tv/#access_token=test-token\r"))
	if err != nil || callback != "https://www.twitch.tv/#access_token=test-token" {
		t.Fatal("hidden terminal input lost pasted callback")
	}
	if callback, err := readHiddenCallback(strings.NewReader("partial-secret\x03")); !errors.Is(err, errInputInterrupted) || callback != "" {
		t.Fatal("Control+C did not discard the terminal input")
	}
}

func TestOnlyUserInterruptEndsLoginWithoutFailure(t *testing.T) {
	_, controlC := readHiddenCallback(strings.NewReader("\x03"))
	for _, test := range []struct {
		name        string
		err         error
		interrupted bool
	}{
		{"粘贴提示处按 Ctrl+C", controlC, true},
		{"请求内部取消", fmt.Errorf("%w: %w", auth.ErrValidateUnavailable, context.Canceled), false},
		{"超过登录时限", context.DeadlineExceeded, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			code := failLogin(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), test.err)
			if code != 1 || strings.Contains(logs.String(), "cli.login_interrupted") != test.interrupted {
				t.Errorf("-login 的提示不符: code=%d logs=%s", code, logs.String())
			}

			application, logger := newStartupApplication(t)
			code = failStartup(t.Context(), application, logger, "启动前登录失败", test.err)
			if stopped := code == 0; stopped != test.interrupted {
				t.Errorf("终端启动的退出码不符: %d", code)
			}
			if last := application.RuntimeState().LastError; (last == "") != test.interrupted {
				t.Errorf("只应在失败时记录原因: %q", last)
			}
		})
	}
}
