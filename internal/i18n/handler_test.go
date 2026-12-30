package i18n

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"testing"
)

func TestHandlerTranslatesMessages(t *testing.T) {
	useSampleLocales(t)

	var output bytes.Buffer
	next := slog.NewJSONHandler(&output, &slog.HandlerOptions{AddSource: true, Level: slog.LevelInfo})
	logger := slog.New(NewHandler(next)).With("a", 1).WithGroup("g").With("b", 2)

	log := func(message string) map[string]any {
		t.Helper()
		output.Reset()
		logger.Info(message, "error", Error("demo.hello"))
		var record map[string]any
		if err := json.Unmarshal(output.Bytes(), &record); err != nil {
			t.Fatalf("日志 %q 无法解析: %v", output.String(), err)
		}
		return record
	}

	record := log("demo.hello")
	if record["msg"] != "你好" {
		t.Errorf("msg = %v", record["msg"])
	}
	group, _ := record["g"].(map[string]any)
	if record["a"] != 1.0 || group["b"] != 2.0 || group["error"] != "你好" {
		t.Errorf("字段或分组丢失: %v", record)
	}
	source, _ := record["source"].(map[string]any)
	if file, _ := source["file"].(string); filepath.Base(file) != "handler_test.go" {
		t.Errorf("source = %v", source)
	}

	Select("en")
	if got := log("demo.hello")["msg"]; got != "hello" {
		t.Errorf("切换语言后 msg = %v", got)
	}
	if got := log("plain {name}")["msg"]; got != "plain {name}" {
		t.Errorf("非 key 消息 msg = %v", got)
	}
	if logger.Enabled(context.Background(), slog.LevelDebug) {
		t.Error("没有沿用下层的日志级别")
	}
}
