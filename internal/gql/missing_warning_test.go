package gql

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestLastingPartialErrorIsWarnedPeriodically(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		client, err := NewClient(ClientOptions{HTTPClient: newTestHTTPClient(t), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		if err != nil {
			t.Fatalf("创建 GQL 客户端失败: %v", err)
		}
		receive := func(operation, field string, index float64) {
			client.resolveResponses([]Response{{
				Data:       map[string]any{"list": []any{map[string]any{}, map[string]any{}}},
				Errors:     []ResponseError{{Message: "server error", Path: []any{"list", index, field}}},
				Extensions: map[string]any{"operationName": operation},
			}}, 0)
		}
		assertWarnings := func(want int) {
			t.Helper()
			if got := strings.Count(logs.String(), "level=WARN"); got != want {
				t.Fatalf("告警次数不匹配: got=%d want=%d\n%s", got, want, logs.String())
			}
		}

		// 每分钟一次，出错的条目在变，持续一小时
		for minute := range 60 {
			receive("Directory", "image", float64(minute%2))
			time.Sleep(time.Minute)
		}
		assertWarnings(3)
		if !strings.Contains(logs.String(), "operation=Directory") || !strings.Contains(logs.String(), "server error (list.0.image)") {
			t.Fatalf("应带上操作名和出错路径: %s", logs.String())
		}

		receive("Directory", "image", 0)
		assertWarnings(4)
		receive("Directory", "owner", 0)
		receive("Inventory", "image", 0)
		assertWarnings(6)
	})
}

func TestWarningNamesNewlyMissingPlace(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	client, err := NewClient(ClientOptions{HTTPClient: newTestHTTPClient(t), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatalf("创建 GQL 客户端失败: %v", err)
	}
	ownerErrors := make([]ResponseError, 4)
	for index := range ownerErrors {
		ownerErrors[index] = ResponseError{Message: "service error", Path: []any{"list", float64(index), "owner"}}
	}
	receive := func(errors ...ResponseError) string {
		logs.Reset()
		client.resolveResponses([]Response{{
			Data:   map[string]any{"list": []any{map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{}}},
			Errors: errors,
		}}, 0)
		return logs.String()
	}

	receive(ownerErrors...)
	if warning := receive(append(ownerErrors, ResponseError{Message: "service error", Path: []any{"list", float64(2), "self"}})...); !strings.Contains(warning, "list.*.self") {
		t.Fatalf("告警应列出新出错的位置: %s", warning)
	}
}
