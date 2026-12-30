package gql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func isRequestError(err error) bool {
	var requestError *RequestError
	return errors.As(err, &requestError)
}

// newStaticClient 返回总是收到 body 的客户端、请求次数和日志
func newStaticClient(t *testing.T, body string) (*Client, *atomic.Int32, *bytes.Buffer) {
	t.Helper()

	requests := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)

	logs := &bytes.Buffer{}
	client, err := NewClient(ClientOptions{
		HTTPClient: newTestHTTPClient(t),
		Endpoint:   server.URL,
		Limiter:    &stubLimiter{},
		Logger:     slog.New(slog.NewTextHandler(logs, nil)),
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("创建 GQL 客户端失败: %v", err)
	}
	return client, requests, logs
}

// serviceErrors 为每个 JSON 路径生成一个 service error
func serviceErrors(paths ...string) string {
	items := make([]string, len(paths))
	for index, path := range paths {
		items[index] = `{"message":"service error","path":` + path + `}`
	}
	return "[" + strings.Join(items, ",") + "]"
}

func TestRequestErrorReportsMissingData(t *testing.T) {
	t.Parallel()

	const campaigns = `{"currentUser":{"login":"a","dropCampaigns":[{"id":"1","owner":{"id":"7"}}]}}`
	for name, test := range map[string]struct {
		data       string
		errors     string
		missing    bool
		incomplete bool
	}{
		"列表本身":       {campaigns, serviceErrors(`["currentUser","dropCampaigns"]`), true, true},
		"列表的上级":      {campaigns, serviceErrors(`["currentUser"]`), true, true},
		"条目内的字段":     {campaigns, serviceErrors(`["currentUser","dropCampaigns",0,"owner"]`), false, true},
		"无关字段":       {campaigns, serviceErrors(`["currentUser","login"]`), false, false},
		"名称前缀相同的字段":  {campaigns, serviceErrors(`["currentUser","dropCampaignsCount"]`), false, false},
		"null 上移到列表": {`{"currentUser":{"dropCampaigns":null}}`, serviceErrors(`["currentUser","dropCampaigns",0,"id"]`), true, true},
		"null 上移到根":  {`null`, serviceErrors(`["currentUser","login"]`), true, true},
		"没有路径":       {campaigns, serviceErrors(`null`), true, true},
		"其中一个没有路径":   {campaigns, serviceErrors(`["currentUser","login"]`, `null`), true, true},
		"路径不存在":      {campaigns, serviceErrors(`["currentUser","dropCampaigns",5,"owner"]`), true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, requests, _ := newStaticClient(t, `{"data":`+test.data+`,"errors":`+test.errors+`}`)

			_, err := client.Do(t.Context(), MustLookup(OperationCampaigns))
			if !isRequestError(err) {
				t.Fatalf("应返回 RequestError，实际为 %v", err)
			}
			if got := IsMissing(err, "currentUser.dropCampaigns"); got != test.missing {
				t.Errorf("IsMissing 不匹配: got=%t want=%t", got, test.missing)
			}
			if got := IsIncomplete(err, "currentUser.dropCampaigns"); got != test.incomplete {
				t.Errorf("IsIncomplete 不匹配: got=%t want=%t", got, test.incomplete)
			}
			if got := requests.Load(); got != 2 {
				t.Errorf("service error 应只重试一次，实际请求 %d 次", got)
			}
		})
	}
}

func TestPathWildcardMatchesOneStep(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		missing, path       string
		isMissing, isInside bool
	}{
		{"list.3.id", "list.*.id", true, true},
		{"list.3", "list.*.id", true, true},
		{"list", "list.*.id", true, true},
		{"list.3.id.x", "list.*.id", false, true},
		{"list.3.name", "list.*.id", false, false},
		{"list.3.items.0.id", "list.*.id", false, false},
		{"list.3.items.0.id", "list.*.items.*.id", true, true},
		{"other.3.id", "list.*.id", false, false},
		{"list.3.id", "list.*", false, true},
	} {
		err := &RequestError{Missing: []string{test.missing}}
		if got := IsMissing(err, test.path); got != test.isMissing {
			t.Errorf("%s 出错时 IsMissing(%s) 不匹配: got=%t want=%t", test.missing, test.path, got, test.isMissing)
		}
		if got := IsIncomplete(err, test.path); got != test.isInside {
			t.Errorf("%s 出错时 IsIncomplete(%s) 不匹配: got=%t want=%t", test.missing, test.path, got, test.isInside)
		}
	}
}

func TestOnlyRequestErrorsLeaveUsableData(t *testing.T) {
	t.Parallel()

	if IsMissing(nil, "currentUser") || IsIncomplete(nil, "currentUser") {
		t.Error("没有错误时数据完整")
	}
	if err := errors.New("connection reset"); !IsMissing(err, "currentUser") || !IsIncomplete(err, "currentUser") {
		t.Error("请求失败时没有数据可用")
	}
}

func TestClientDoBatchReportsErrorsPerItem(t *testing.T) {
	t.Parallel()

	client, requests, _ := newStaticClient(t, `[
		{"data":{"user":null},"errors":[{"message":"service error","path":["user"]}]},
		{"data":{"user":{"id":"2"}}},
		{"data":{"user":{"id":"3","stream":null}},"errors":[{"message":"server error","path":["user","stream"]}]}
	]`)

	operation := MustLookup(OperationCampaigns)
	results, err := client.DoBatch(t.Context(), []Operation{operation, operation, operation})
	if err != nil {
		t.Fatalf("单个条目出错不应使整批失败: %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("service error 应只重试一次，实际请求 %d 次", got)
	}
	for index, want := range []string{"service error (user)，已重试 1 次", "", "server error (user.stream)，已重试 1 次"} {
		if want == "" && results[index].Err != nil || want != "" && (results[index].Err == nil || results[index].Err.Error() != want) {
			t.Errorf("第 %d 个条目的错误不匹配: got=%v want=%q", index, results[index].Err, want)
		}
	}
	for index, id := range map[int]string{1: "2", 2: "3"} {
		user := results[index].Response.Data.(map[string]any)["user"].(map[string]any)
		if user["id"] != id {
			t.Errorf("第 %d 个条目的数据不匹配: %v", index, user)
		}
	}
}

func TestClientDoBatchKeepsOtherItemsWhenOneKeepsTimingOut(t *testing.T) {
	t.Parallel()

	client, requests, _ := newStaticClient(t, `[
		{"data":{"user":{"id":"1"}}},
		{"data":{"user":null},"errors":[{"message":"service timeout","path":["user"]}]}
	]`)

	operation := MustLookup(OperationCampaigns)
	results, err := client.DoBatch(t.Context(), []Operation{operation, operation})
	if err != nil {
		t.Fatalf("单个条目一直超时不应使整批失败: %v", err)
	}
	if got := requests.Load(); got != defaultMaxAttempts {
		t.Fatalf("请求次数不匹配: got=%d want=%d", got, defaultMaxAttempts)
	}
	if user := results[0].Response.Data.(map[string]any)["user"]; results[0].Err != nil || user == nil {
		t.Fatalf("其他条目应正常返回: data=%v err=%v", user, results[0].Err)
	}
	if err := results[1].Err; !isRequestError(err) || !strings.Contains(err.Error(), "service timeout (user)，已重试 4 次") {
		t.Fatalf("超时的条目应说明原因和重试次数，实际为 %v", err)
	}
}

func TestClientDoReturnsPartialDataAfterRetries(t *testing.T) {
	t.Parallel()

	client, requests, _ := newStaticClient(t, `{"data":{"currentUser":{"login":null,"dropCampaigns":[]}},"errors":[{"message":"service timeout","path":["currentUser","login"]}]}`)

	_, err := client.Do(t.Context(), MustLookup(OperationCampaigns))
	if !isRequestError(err) || IsMissing(err, "currentUser.dropCampaigns") {
		t.Fatalf("重试用尽后没有出错的数据应可用，实际为 %v", err)
	}
	if got := requests.Load(); got != defaultMaxAttempts {
		t.Fatalf("请求次数不匹配: got=%d want=%d", got, defaultMaxAttempts)
	}
}

func TestClientDoBatchLogsExpiredHashOnce(t *testing.T) {
	t.Parallel()

	client, requests, logs := newStaticClient(t, `[
		{"errors":[{"message":"PersistedQueryNotFound"}],"extensions":{"operationName":"ViewerDropsDashboard"}},
		{"errors":[{"message":"PersistedQueryNotFound"}],"extensions":{"operationName":"ViewerDropsDashboard"}}
	]`)

	operation := MustLookup(OperationCampaigns)
	results, err := client.DoBatch(t.Context(), []Operation{operation, operation})
	if err != nil {
		t.Fatalf("DoBatch 返回错误: %v", err)
	}
	for index, result := range results {
		if !isRequestError(result.Err) {
			t.Errorf("第 %d 个条目应返回 RequestError，实际为 %v", index, result.Err)
		}
	}
	if got := strings.Count(logs.String(), "gql.persisted_query_expired"); got != 1 || requests.Load() != 2 {
		t.Fatalf("应重试一次后只告警一次: 告警 %d 次，请求 %d 次", got, requests.Load())
	}
}
