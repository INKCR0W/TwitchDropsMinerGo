package gql

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClientRetriesOnceWithFreshHeadersAfterUnauthorized(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		accepted string
	}{
		{"新凭据有效", "OAuth fresh"},
		{"新凭据仍被拒绝", ""},
	} {
		for kind, request := range requestKinds {
			t.Run(test.name+"/"+kind, func(t *testing.T) {
				var sent []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					authorization := r.Header.Get("Authorization")
					sent = append(sent, authorization)
					if authorization != test.accepted {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = io.WriteString(w, `{"error":"Unauthorized","status":401,"message":"token is invalid"}`)
						return
					}
					writeEmptyData(w, r)
				}))
				defer server.Close()

				authorization := "OAuth stale"
				limiter := &stubLimiter{}
				client, err := NewClient(ClientOptions{
					HTTPClient: newTestHTTPClient(t),
					Endpoint:   server.URL,
					Limiter:    limiter,
					HeadersProvider: func(context.Context) (http.Header, error) {
						return http.Header{"Authorization": {authorization}}, nil
					},
					OnUnauthorized: func() { authorization = "OAuth fresh" },
				})
				if err != nil {
					t.Fatalf("创建 GQL 客户端失败: %v", err)
				}

				err = request(t.Context(), client)
				if test.accepted != "" && err != nil {
					t.Fatalf("换用新凭据后应成功: %v", err)
				}
				if test.accepted == "" && (err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "token is invalid")) {
					t.Fatalf("错误应说明状态码和原因，实际为 %v", err)
				}
				if got := strings.Join(sent, ","); got != "OAuth stale,OAuth fresh" {
					t.Fatalf("应只用新请求头重试一次，实际发送 %q", got)
				}
				if calls := limiter.calls.Load(); calls != 2 {
					t.Fatalf("重试也应经过限流，实际限流 %d 次", calls)
				}
			})
		}
	}
}

func TestClientReportsStatusOfRejectedRequest(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		status int
		body   string
		reason string
	}{
		{http.StatusBadRequest, `{"error":"Bad Request","status":400,"message":"client id is invalid"}`, "client id is invalid"},
		{http.StatusForbidden, "<html>request blocked</html>", "request blocked"},
	} {
		for kind, request := range requestKinds {
			t.Run(http.StatusText(test.status)+"/"+kind, func(t *testing.T) {
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					attempts.Add(1)
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
				}))
				defer server.Close()

				client, err := NewClient(ClientOptions{
					HTTPClient:     newTestHTTPClient(t),
					Endpoint:       server.URL,
					Limiter:        &stubLimiter{},
					OnUnauthorized: func() { t.Error("只有 401 说明凭据失效") },
				})
				if err != nil {
					t.Fatalf("创建 GQL 客户端失败: %v", err)
				}

				err = request(t.Context(), client)
				if !IsRequestError(err) || !strings.Contains(err.Error(), strconv.Itoa(test.status)) || !strings.Contains(err.Error(), test.reason) {
					t.Fatalf("错误应说明状态码和原因，实际为 %v", err)
				}
				if attempts.Load() != 1 {
					t.Fatalf("不应重试，实际请求 %d 次", attempts.Load())
				}
			})
		}
	}
}

var requestKinds = map[string]func(context.Context, *Client) error{
	"单个请求": func(ctx context.Context, client *Client) error {
		_, err := client.Do(ctx, MustLookup(OperationInventory))
		return err
	},
	"批量请求": func(ctx context.Context, client *Client) error {
		_, err := client.DoBatch(ctx, []Operation{MustLookup(OperationInventory)})
		return err
	},
}

func writeEmptyData(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	reply := `{"data":{}}`
	if strings.HasPrefix(string(body), "[") {
		reply = "[" + reply + "]"
	}
	_, _ = io.WriteString(w, reply)
}
