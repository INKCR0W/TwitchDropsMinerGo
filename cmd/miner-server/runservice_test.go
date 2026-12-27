package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/inventory"
	"twitchdropsminergo/internal/pubsub"
	"twitchdropsminergo/internal/scheduler"
	"twitchdropsminergo/internal/watch"
)

func TestRunServiceStopsOnCancellation(t *testing.T) {
	t.Parallel()

	stopped := make(chan struct{})
	service := stubRunner{
		run: func(ctx context.Context) error {
			<-ctx.Done()
			close(stopped)
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	if err := runServiceWithTimeout(ctx, cancel, 200*time.Millisecond,
		namedRunner{name: "应用状态持久化", runner: stubRunner{}},
		namedRunner{name: "调度服务", runner: service},
	); err != nil {
		t.Fatalf("runServiceWithTimeout 返回错误: %v", err)
	}

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("服务在取消后未及时退出")
	}
}

func TestRunServiceReturnsFirstWorkerError(t *testing.T) {
	t.Parallel()

	service := stubRunner{
		run: func(context.Context) error {
			return errors.New("worker failed")
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := runServiceWithTimeout(ctx, cancel, 200*time.Millisecond,
		namedRunner{name: "应用状态持久化", runner: stubRunner{}},
		namedRunner{name: "调度服务", runner: service},
	)
	if err == nil || !strings.Contains(err.Error(), "worker failed") {
		t.Fatalf("期望返回首个 worker 错误，实际为 %v", err)
	}
}

func TestRunServiceTimesOutWhenWorkerIgnoresCancellation(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	service := stubRunner{
		run: func(ctx context.Context) error {
			<-ctx.Done()
			<-release
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	err := runServiceWithTimeout(ctx, cancel, 50*time.Millisecond,
		namedRunner{name: "应用状态持久化", runner: stubRunner{}},
		namedRunner{name: "调度服务", runner: service},
	)
	close(release)
	if !errors.Is(err, errRuntimeShutdownTimeout) {
		t.Fatalf("期望返回退出超时错误，实际为 %v", err)
	}
}

func TestRunServiceStopsWhileTrackerValidationStalls(t *testing.T) {
	f := newPortableFixture(t, "old-token")
	f.stallValidation.Store(true)
	gqlClient, err := gql.NewClient(gql.ClientOptions{
		HTTPClient:      f.client,
		HeadersProvider: f.state.HeadersProvider(auth.HeadersOptions{GQL: true}),
		Endpoint:        f.address.String() + "/gql",
	})
	if err != nil {
		t.Fatal(err)
	}
	tracker, err := watch.NewTracker(watch.Options{GQLClient: gqlClient, HTTPClient: f.client, AuthState: f.state, OnlineDelay: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tracker.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	refresherAuth := announcedAuthState{portableAuthState: f.state, validating: make(chan struct{}, 1)}
	refresher, err := inventory.NewRefresher(inventory.Options{GQLClient: gqlClient, AuthState: refresherAuth})
	if err != nil {
		t.Fatal(err)
	}
	pubsubManager, err := pubsub.NewManager(pubsub.Options{Auth: f.state})
	if err != nil {
		t.Fatal(err)
	}
	service, err := scheduler.New(scheduler.Options{
		Settings:  config.DefaultSettings(),
		Refresher: refresher,
		Tracker:   tracker,
		PubSub:    pubsubManager,
		GQLClient: gqlClient,
		AuthState: f.state,
	})
	if err != nil {
		t.Fatal(err)
	}

	tracker.AddChannel(domain.Channel{ID: 1, Login: "channel"})
	if err := tracker.CheckOnline(1); err != nil {
		t.Fatal(err)
	}
	f.waitForStalledValidation(t)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runServiceWithTimeout(ctx, cancel, 5*time.Second, namedRunner{name: "调度服务", runner: service})
	}()
	<-refresherAuth.validating
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("后台校验无响应时应正常停机: %v", err)
	}
}

// announcedAuthState 在开始校验前发出通知
type announcedAuthState struct {
	*portableAuthState
	validating chan struct{}
}

func (s announcedAuthState) Validate(ctx context.Context) error {
	s.validating <- struct{}{}
	return s.portableAuthState.Validate(ctx)
}

type stubRunner struct {
	run func(context.Context) error
}

func (s stubRunner) Run(ctx context.Context) error {
	if s.run == nil {
		<-ctx.Done()
		return nil
	}
	return s.run(ctx)
}
