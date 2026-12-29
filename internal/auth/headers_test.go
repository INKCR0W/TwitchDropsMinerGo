package auth

import (
	"context"
	"net/http"
	"testing"

	"twitchdropsminergo/internal/httpclient"
)

func TestStateHeadersProviderReturnsAuthenticatedGQLHeaders(t *testing.T) {
	t.Parallel()

	state, _ := loginTestState(t, http.StatusOK, httpclient.AndroidAppClient.ClientID, "42")
	state.generateSession = func() (string, error) { return "0123456789abcdef", nil }
	state.updatePersistentCookies("token-1", "42")

	headers, err := state.HeadersProvider(HeadersOptions{GQL: true})(context.Background())
	if err != nil {
		t.Fatalf("HeadersProvider 返回错误: %v", err)
	}
	if got := headers.Get("Authorization"); got != "OAuth token-1" {
		t.Fatalf("Authorization 请求头不匹配: %q", got)
	}
	if got := headers.Get("X-Device-Id"); got != "device-1" {
		t.Fatalf("X-Device-Id 请求头不匹配: %q", got)
	}
	if got := headers.Get("Client-Session-Id"); got != "0123456789abcdef" {
		t.Fatalf("Client-Session-Id 请求头不匹配: %q", got)
	}
}
