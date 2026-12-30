package scheduler

import (
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *logBuffer) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&logSyncWriter{b: b}, nil))
}

func (b *logBuffer) contains(substr string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Contains(b.buf.String(), substr)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var logMessagePattern = regexp.MustCompile(`(?m)^time=\S+ level=\S+ msg=("[^"]*"|\S+)`)

// assertLogMessages 要求日志恰好依次是这些消息，多出任何一条都算失败
func assertLogMessages(t *testing.T, logs *logBuffer, want ...string) {
	t.Helper()
	output := logs.String()
	var got []string
	for _, match := range logMessagePattern.FindAllStringSubmatch(output, -1) {
		got = append(got, match[1])
	}
	if !slices.Equal(got, want) {
		t.Fatalf("日志消息应为 %v, 实际 %v:\n%s", want, got, output)
	}
}

type logSyncWriter struct {
	b *logBuffer
}

func (w *logSyncWriter) Write(p []byte) (int, error) {
	w.b.mu.Lock()
	defer w.b.mu.Unlock()
	return w.b.buf.Write(p)
}
