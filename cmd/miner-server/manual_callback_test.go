package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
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
	if callback, err := readHiddenCallback(strings.NewReader("partial-secret\x03")); !errors.Is(err, context.Canceled) || callback != "" {
		t.Fatal("Control+C did not discard the terminal input")
	}
}
