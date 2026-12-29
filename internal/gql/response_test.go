package gql

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientTurnsServerErrorPathIntoNil(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
			"data":{"currentUser":{"dropCampaigns":[{"id":"1"},{"id":"2"}]}},
			"errors":[{"message":"server error","path":["currentUser","dropCampaigns",1]}],
			"extensions":{"operationName":"ViewerDropsDashboard"}
		}`)
	}))
	defer server.Close()

	client, err := NewClient(ClientOptions{
		HTTPClient: newTestHTTPClient(t),
		Endpoint:   server.URL,
	})
	if err != nil {
		t.Fatalf("创建 GQL 客户端失败: %v", err)
	}

	response, err := client.Do(context.Background(), MustLookup(OperationCampaigns))
	if !isRequestError(err) || !strings.Contains(err.Error(), "server error (currentUser.dropCampaigns.1)") {
		t.Fatalf("应返回带出错路径的 RequestError，实际为 %v", err)
	}

	data, ok := response.Data.(map[string]any)
	if !ok {
		t.Fatalf("响应 data 类型不匹配: %T", response.Data)
	}
	currentUser, ok := data["currentUser"].(map[string]any)
	if !ok {
		t.Fatalf("currentUser 类型不匹配: %T", data["currentUser"])
	}
	dropCampaigns, ok := currentUser["dropCampaigns"].([]any)
	if !ok {
		t.Fatalf("dropCampaigns 类型不匹配: %T", currentUser["dropCampaigns"])
	}
	if dropCampaigns[1] != nil {
		t.Fatalf("server error 路径未被置空: %#v", dropCampaigns)
	}
}

func TestClientReturnsErrorWhenServerErrorIsMixedWithUnknownError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
			"data":{"currentUser":{"dropCampaigns":[{"id":"1"},{"id":"2"}]}},
			"errors":[
				{"message":"server error","path":["currentUser","dropCampaigns",1]},
				{"message":"Unauthorized"}
			],
			"extensions":{"operationName":"ViewerDropsDashboard"}
		}`)
	}))
	defer server.Close()

	client, err := NewClient(ClientOptions{
		HTTPClient: newTestHTTPClient(t),
		Endpoint:   server.URL,
	})
	if err != nil {
		t.Fatalf("创建 GQL 客户端失败: %v", err)
	}

	_, err = client.Do(context.Background(), MustLookup(OperationCampaigns))
	if !isRequestError(err) {
		t.Fatalf("混合未知错误应返回 RequestError，实际为 %v", err)
	}
}

func TestClientNullifiesAllServerErrorPaths(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
			"data":{"currentUser":{"dropCampaigns":[{"id":"1"},{"id":"2"},{"id":"3"}]}},
			"errors":[
				{"message":"server error","path":["currentUser","dropCampaigns",0]},
				{"message":"server error","path":["currentUser","dropCampaigns",2]}
			],
			"extensions":{"operationName":"ViewerDropsDashboard"}
		}`)
	}))
	defer server.Close()

	client, err := NewClient(ClientOptions{
		HTTPClient: newTestHTTPClient(t),
		Endpoint:   server.URL,
	})
	if err != nil {
		t.Fatalf("创建 GQL 客户端失败: %v", err)
	}

	response, err := client.Do(context.Background(), MustLookup(OperationCampaigns))
	const wantMessage = "server error (currentUser.dropCampaigns.0); server error (currentUser.dropCampaigns.2)，共 2 处错误"
	if !isRequestError(err) || !strings.Contains(err.Error(), wantMessage) {
		t.Fatalf("应返回 RequestError 并说明各处错误，实际为 %v", err)
	}
	data := response.Data.(map[string]any)
	currentUser := data["currentUser"].(map[string]any)
	dropCampaigns := currentUser["dropCampaigns"].([]any)
	if dropCampaigns[0] != nil || dropCampaigns[2] != nil {
		t.Fatalf("所有 server error path 都应置空: %#v", dropCampaigns)
	}
}

func TestClientReportsIntegrityErrorLikeOthers(t *testing.T) {
	t.Parallel()

	client, requests, _ := newStaticClient(t, `{
		"data":{"currentUser":{"login":"a","dropCampaigns":null}},
		"errors":[{"message":"failed integrity check","path":["currentUser","dropCampaigns"]}]
	}`)

	response, err := client.Do(t.Context(), MustLookup(OperationCampaigns))
	if !isRequestError(err) || !IsMissing(err, "currentUser.dropCampaigns") || IsMissing(err, "currentUser.login") {
		t.Fatalf("应返回 RequestError 并说明哪里没查到，实际为 %v", err)
	}
	if login := response.Data.(map[string]any)["currentUser"].(map[string]any)["login"]; login != "a" {
		t.Fatalf("查到的数据应保留: %v", response.Data)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("重试也通不过校验，实际请求 %d 次", got)
	}
}

func TestClientReportsTopLevelErrorWithData(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
			"data":{"rewardCampaignsAvailableToUser":[]},
			"error":"Unauthorized",
			"message":"missing token",
			"extensions":{"operationName":"ViewerDropsDashboard"}
		}`)
	}))
	defer server.Close()

	client, err := NewClient(ClientOptions{
		HTTPClient: newTestHTTPClient(t),
		Endpoint:   server.URL,
	})
	if err != nil {
		t.Fatalf("创建 GQL 客户端失败: %v", err)
	}

	_, err = client.Do(context.Background(), MustLookup(OperationCampaigns))
	if !isRequestError(err) {
		t.Fatalf("顶层 error 应使请求失败，实际为 %v", err)
	}
}
