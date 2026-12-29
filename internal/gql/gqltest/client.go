// Package gqltest 提供连接本机假服务器的 GQL 客户端
package gqltest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
)

type unlimited struct{}

func (unlimited) Wait(context.Context) error { return nil }

// NewClient 返回真实的 GQL 客户端，每个操作的响应由 reply 给出，reply 可能被并发调用
func NewClient(t *testing.T, reply func(gql.Operation) gql.Response) *gql.Client {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("读取 GQL 请求失败: %v", err)
			return
		}

		var payload any
		if bytes.HasPrefix(body, []byte("[")) {
			operations := decode[[]gql.Operation](t, body)
			responses := make([]gql.Response, len(operations))
			for index, operation := range operations {
				responses[index] = reply(operation)
			}
			payload = responses
		} else {
			payload = reply(decode[gql.Operation](t, body))
		}
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			t.Errorf("写入 GQL 响应失败: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	httpClient, err := httpclient.New(httpclient.Options{
		Settings:    config.Settings{ConnectionQuality: 1},
		CookiesPath: filepath.Join(t.TempDir(), "cookies.json"),
	})
	if err != nil {
		t.Fatalf("创建 HTTP 客户端失败: %v", err)
	}
	client, err := gql.NewClient(gql.ClientOptions{
		HTTPClient: httpClient,
		Endpoint:   server.URL,
		Limiter:    unlimited{},
		Sleep:      func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	if err != nil {
		t.Fatalf("创建 GQL 客户端失败: %v", err)
	}
	return client
}

// ErrorAt 返回出错位置为 path 的响应错误，路径中的数字是列表下标，客户端会把该处的数据置空
func ErrorAt(message, path string) gql.ResponseError {
	var steps []any
	for step := range strings.SplitSeq(path, ".") {
		if index, err := strconv.Atoi(step); err == nil {
			steps = append(steps, index)
		} else {
			steps = append(steps, step)
		}
	}
	return gql.ResponseError{Message: message, Path: steps}
}

func decode[T any](t *testing.T, body []byte) T {
	var value T
	if err := json.Unmarshal(body, &value); err != nil {
		t.Errorf("解析 GQL 请求失败: %v", err)
	}
	return value
}
