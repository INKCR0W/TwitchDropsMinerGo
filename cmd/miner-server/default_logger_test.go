package main

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"
)

func TestUseDefaultLoggerRestoresPreviousOutput(t *testing.T) {
	var original, active bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&original)
	defer log.SetOutput(previous)

	restore := useDefaultLogger(slog.New(slog.NewTextHandler(&active, nil)))
	slog.Warn("while-running")
	restore()
	slog.Warn("slog-after-stop")
	log.Print("log-after-stop")

	if got := active.String(); !strings.Contains(got, "while-running") || strings.Contains(got, "after-stop") {
		t.Errorf("只应接收停机前的日志: %s", got)
	}
	if got := original.String(); strings.Contains(got, "while-running") || strings.Count(got, "after-stop") != 2 {
		t.Errorf("恢复后 slog 和 log 都应写回原处: %s", got)
	}
}
