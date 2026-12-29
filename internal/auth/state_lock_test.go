package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"twitchdropsminergo/internal/httpclient"
)

func TestSnapshotIsAvailableDuringValidation(t *testing.T) {
	t.Parallel()

	validating := make(chan struct{})
	reply := make(chan struct{})
	state, _ := loginTestStateReplying(t, func() int {
		close(validating)
		<-reply
		return http.StatusOK
	}, httpclient.AndroidAppClient.ClientID, "42")
	state.updatePersistentCookies("token", "42")

	validated := make(chan error, 1)
	go func() { validated <- state.Validate(context.Background()) }()
	defer func() {
		close(reply)
		if err := <-validated; err != nil {
			t.Errorf("Validate 返回错误: %v", err)
		}
	}()
	select {
	case <-validating:
	case <-time.After(5 * time.Second):
		t.Fatal("校验请求未到达服务端")
	}

	snapshotDone := make(chan Snapshot, 1)
	go func() { snapshotDone <- state.Snapshot() }()
	select {
	case <-snapshotDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Snapshot 不应等待正在进行的校验")
	}
}

func TestValidateStopsWaitingForStalledValidationWhenContextEnds(t *testing.T) {
	t.Parallel()

	requestStarted := make(chan struct{}, httpclient.DefaultMaxAttempts)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requestStarted <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	info := httpclient.AndroidAppClient
	info.ClientURL = server.URL
	client := newTestAuthHTTPClient(t, info)
	state, err := New(Options{HTTPClient: client, ClientInfo: info, ValidateEndpoint: server.URL})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	state.accessToken = "token"

	holderCtx, stopHolder := context.WithCancel(t.Context())
	holderDone := make(chan error, 1)
	go func() { holderDone <- state.Validate(holderCtx) }()
	defer func() {
		stopHolder()
		<-holderDone
	}()
	select {
	case <-requestStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("校验请求未到达服务端")
	}

	waiterCtx, cancelWaiter := context.WithCancel(t.Context())
	waiterDone := make(chan error, 1)
	go func() { waiterDone <- state.Validate(waiterCtx) }()
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("应返回 context.Canceled，实际为 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 已取消，不应继续等待正在进行的校验")
	}
}
