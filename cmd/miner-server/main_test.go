package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/pubsub"
	"twitchdropsminergo/internal/scheduler"
)

func TestParseArgsAppliesDefaults(t *testing.T) {
	t.Parallel()

	options, err := parseArgs(nil)
	if err != nil {
		t.Fatalf("parseArgs 返回错误: %v", err)
	}
	if options.RuntimeDir == "" {
		t.Fatalf("默认参数不匹配: %#v", options)
	}
}

func TestBuildRuntimeObservationMapsSnapshots(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 4, 11, 9, 0, 0, 0, time.UTC)
	settings := config.DefaultSettings()
	settings.Proxy = "http://user:pass@proxy.example.com:8080"

	campaign, err := domain.NewCampaign(domain.CampaignSpec{
		ID:       "campaign-1",
		Name:     "Campaign",
		Game:     domain.Game{ID: 1, Name: "Game", SlugText: "game"},
		Linked:   true,
		StartsAt: now.Add(-time.Hour),
		EndsAt:   now.Add(2 * time.Hour),
		Status:   "ACTIVE",
		Drops: []domain.TimedDropSpec{
			{
				ID:                 "drop-1",
				Name:               "Drop",
				Benefits:           []domain.Benefit{{ID: "benefit-1", Name: "Reward", Type: domain.BenefitTypeDirectEntitlement}},
				StartsAt:           now.Add(-time.Hour),
				EndsAt:             now.Add(time.Hour),
				ClaimID:            "claim-1",
				RealCurrentMinutes: 10,
				RequiredMinutes:    30,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewCampaign 返回错误: %v", err)
	}

	observation := buildRuntimeObservation(settings, auth.Snapshot{UserID: 42}, scheduler.StatusSnapshot{
		State:             scheduler.StateChannelSwitch,
		WantedGames:       []domain.Game{{ID: 1, Name: "Game", SlugText: "game"}},
		WatchingChannelID: 9,
		Channels: []domain.Channel{
			{
				ID:          9,
				Login:       "watching",
				DisplayName: "Watching",
				Stream: &domain.Stream{
					BroadcastID:  99,
					Game:         &domain.Game{ID: 1, Name: "Game", SlugText: "game"},
					Viewers:      120,
					Title:        "Live",
					DropsEnabled: true,
				},
			},
		},
		PubSub: pubsub.Status{
			Running:    true,
			Endpoint:   "wss://pubsub.example.com",
			TopicCount: 2,
			Shards: []pubsub.ShardStatus{
				{
					Index:          0,
					State:          pubsub.ShardStateConnected,
					Connected:      true,
					TopicCount:     2,
					SubmittedCount: 2,
				},
			},
		},
	}, campaign, now)

	if !observation.Auth.LoggedIn || observation.Auth.UserID != 42 {
		t.Fatalf("认证状态映射错误: %#v", observation.Auth)
	}
	if observation.Schedule.State != string(scheduler.StateChannelSwitch) {
		t.Fatalf("调度状态映射错误: %#v", observation.Schedule)
	}
	if observation.Schedule.ChannelCount != 1 || observation.Schedule.Channels[0].Login != "watching" {
		t.Fatalf("频道状态映射错误: %#v", observation.Schedule.Channels)
	}
	if observation.Schedule.PubSub.TopicCount != 2 || !observation.Schedule.PubSub.Running {
		t.Fatalf("PubSub 状态映射错误: %#v", observation.Schedule.PubSub)
	}
	if observation.Schedule.ActiveCampaign == nil || observation.Schedule.ActiveCampaign.ID != "campaign-1" {
		t.Fatalf("活动快照映射错误: %#v", observation.Schedule.ActiveCampaign)
	}
	if observation.Schedule.ActiveDrop == nil || observation.Schedule.ActiveDrop.ID != "drop-1" || !observation.Schedule.ActiveDrop.Claimable {
		t.Fatalf("掉宝快照映射错误: %#v", observation.Schedule.ActiveDrop)
	}
	if observation.Settings.Proxy != "http://proxy.example.com:8080" {
		t.Fatalf("设置应已脱敏: %#v", observation.Settings)
	}
}

func TestLocalStateSyncPersistsObservation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 4, 11, 10, 0, 0, 0, time.UTC)
	settings := config.DefaultSettings()
	settings.Proxy = "http://user:pass@proxy.example.com:8080"
	target := &stubLocalStateTarget{
		settings: settings,
	}
	syncer := &localStateSync{
		application: target,
		auth:        stubAuthSnapshotProvider{snapshot: auth.Snapshot{UserID: 77}},
		scheduler: stubSchedulerStateProvider{
			snapshot: scheduler.StatusSnapshot{
				State:    scheduler.StateIdle,
				Channels: []domain.Channel{{ID: 9, Login: "watching"}},
			},
		},
		interval: time.Hour,
		now: func() time.Time {
			return now
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- syncer.Run(ctx)
	}()

	deadline := time.After(time.Second)
	for {
		target.mu.Lock()
		count := len(target.observations)
		target.mu.Unlock()
		if count > 0 {
			break
		}

		select {
		case <-deadline:
			t.Fatal("本地状态同步未写入观察快照")
		case <-time.After(10 * time.Millisecond):
		}
	}

	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run 返回错误: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("本地状态同步在取消后未退出")
	}

	target.mu.Lock()
	observation := target.observations[0]
	target.mu.Unlock()

	if observation.Auth.UserID != 77 {
		t.Fatalf("认证快照未写入: %#v", observation.Auth)
	}
	if observation.Settings.Proxy != "http://proxy.example.com:8080" {
		t.Fatalf("设置快照应已脱敏: %#v", observation.Settings)
	}
}

func TestLocalStateSyncContinuesAfterWriteError(t *testing.T) {
	t.Parallel()

	target := &flakyStateTarget{}
	syncer := newLocalStateSync(
		target,
		stubAuthSnapshotProvider{},
		stubSchedulerStateProvider{},
	)
	syncer.interval = time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- syncer.Run(ctx)
	}()

	deadline := time.After(time.Second)
	for {
		target.mu.Lock()
		calls := target.calls
		target.mu.Unlock()
		if calls >= 2 {
			cancel()
			break
		}
		select {
		case err := <-done:
			t.Fatalf("状态同步不应因首次写失败退出: %v", err)
		case <-deadline:
			t.Fatal("状态同步没有重试")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	if err := <-done; err != nil {
		t.Fatalf("取消后应正常退出，实际: %v", err)
	}
}

func TestBuildRuntimeObservationHealth(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 14, 12, 0, 30, 0, time.UTC)
	loggedIn := auth.Snapshot{UserID: 42}

	cases := []struct {
		name     string
		auth     auth.Snapshot
		snapshot scheduler.StatusSnapshot
		reason   string
	}{
		{name: "未登录立即不健康", reason: auth.ErrLoginRequired.Error()},
		{name: "未登录先于其他原因", snapshot: scheduler.StatusSnapshot{
			LastError: "持续失败", ErrorSince: now.Add(-time.Hour),
		}, reason: auth.ErrLoginRequired.Error()},
		{name: "刚启动", auth: loggedIn},
		{name: "步骤失败不满时限", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			LastError: "抖动", ErrorSince: now.Add(time.Second - stepFailureLimit),
		}},
		{name: "步骤失败满时限", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			LastError: "持续失败", ErrorSince: now.Add(-stepFailureLimit), LastProgressAt: now.Add(-time.Hour),
		}, reason: "持续失败"},
		{name: "步骤失败但有进展", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			LastError: "持续失败", ErrorSince: now.Add(-time.Hour), LastProgressAt: now.Add(time.Second - stepFailureLimit),
		}},
		{name: "步骤失败且进展停了满时限", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			LastError: "持续失败", ErrorSince: now.Add(-time.Hour), LastProgressAt: now.Add(-stepFailureLimit),
		}, reason: "持续失败"},
		{name: "观看不满时限", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			WatchingSince: now.Add(time.Second - noProgressLimit), LastProgressAt: now.Add(-5 * time.Hour),
		}},
		{name: "观看满时限", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			WatchingSince: now.Add(-noProgressLimit),
		}, reason: "没有任何进展"},
		{name: "观看很久且有进展", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			WatchingSince: now.Add(-5 * time.Hour), LastProgressAt: now.Add(time.Second - noProgressLimit),
		}},
		{name: "领取失败不满时限", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			ClaimFailure: scheduler.ClaimFailure{Since: now.Add(time.Second - claimFailureLimit)},
		}},
		{name: "没有进展先于领取失败", auth: loggedIn, snapshot: scheduler.StatusSnapshot{
			WatchingSince: now.Add(-noProgressLimit), ClaimFailure: scheduler.ClaimFailure{Since: now.Add(-claimFailureLimit)},
		}, reason: "没有任何进展"},
		{name: "空闲很久", auth: loggedIn, snapshot: scheduler.StatusSnapshot{LastProgressAt: now.Add(-5 * time.Hour)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			observation := buildRuntimeObservation(config.DefaultSettings(), tc.auth, tc.snapshot, nil, now)
			if observation.Healthy != (tc.reason == "") || observation.Healthy != (observation.LastError == "") ||
				!strings.Contains(observation.LastError, tc.reason) {
				t.Fatalf("健康结论不匹配: healthy=%v reason=%q，应包含 %q", observation.Healthy, observation.LastError, tc.reason)
			}
			if !observation.Heartbeat.Equal(now.Truncate(time.Minute)) {
				t.Fatalf("Heartbeat 应截断到分钟: %v", observation.Heartbeat)
			}
			if observation.Schedule.LastError != tc.snapshot.LastError {
				t.Fatalf("LastError 未透传: %q", observation.Schedule.LastError)
			}
		})
	}
}
