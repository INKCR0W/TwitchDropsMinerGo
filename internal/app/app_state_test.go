package app

import (
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
)

func TestUpdateSettingsPersistsAndClonesValues(t *testing.T) {
	t.Parallel()

	stateStore := &memoryStateStore{}
	store := &memorySettingsStore{}
	application, err := New(Options{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		StateStore: stateStore,
		Settings:   store,
		Now: func() time.Time {
			return time.Date(2026, 4, 11, 10, 0, 0, 0, time.UTC)
		},
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	settings := config.DefaultSettings()
	settings.Priority = []string{"A"}
	settings.Proxy = "http://user:pass@proxy.example.com:8080"

	if err := application.UpdateSettings(settings); err != nil {
		t.Fatalf("UpdateSettings 返回错误: %v", err)
	}

	settings.Priority[0] = "B"

	current := application.Settings()
	if current.Priority[0] != "A" {
		t.Fatalf("App 持有的 Priority 不应受外部切片影响: %#v", current.Priority)
	}
	if store.settings.Priority[0] != "A" {
		t.Fatalf("Store 持有的 Priority 不应受外部切片影响: %#v", store.settings.Priority)
	}
	if stateStore.state.Settings.Proxy != "http://proxy.example.com:8080" {
		t.Fatalf("状态快照中的代理应脱敏，实际为 %q", stateStore.state.Settings.Proxy)
	}
}

func TestUpdateObservationPersistsAndClonesSnapshot(t *testing.T) {
	t.Parallel()

	stamp := time.Date(2026, 4, 11, 11, 0, 0, 0, time.UTC)
	stateStore := &memoryStateStore{}
	application, err := New(Options{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		StateStore: stateStore,
		Now: func() time.Time {
			return stamp
		},
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	observation := Observation{
		Healthy: true,
		Auth: AuthStatus{
			LoggedIn: true,
			UserID:   42,
		},
		Schedule: ScheduleStatus{
			State:             "CHANNEL_SWITCH",
			WantedGames:       []GameStatus{{ID: 1, Name: "Game", Slug: "game"}},
			WatchingChannelID: 9,
			ChannelCount:      1,
			Channels: []ChannelStatus{
				{
					ID:    9,
					Login: "watching",
					Stream: &StreamStatus{
						Title: "Live",
						Game:  &GameStatus{ID: 1, Name: "Game", Slug: "game"},
					},
				},
			},
			ActiveCampaign: &CampaignStatus{
				ID:               "campaign",
				Name:             "Campaign",
				RemainingMinutes: 30,
			},
			ActiveDrop: &DropStatus{
				ID:              "drop",
				Name:            "Drop",
				CurrentMinutes:  10,
				RequiredMinutes: 30,
			},
		},
	}
	observation.Settings = config.DefaultSettings()
	observation.Settings.Proxy = "http://user:pass@proxy.example.com:8080"

	if err := application.UpdateObservation(observation); err != nil {
		t.Fatalf("UpdateObservation 返回错误: %v", err)
	}

	observation.Schedule.Channels[0].Login = "mutated"
	observation.Schedule.WantedGames[0].Name = "Mutated"

	state := application.RuntimeState()
	if state.Auth.UserID != 42 {
		t.Fatalf("认证快照未落盘: %#v", state.Auth)
	}
	if state.Schedule.Channels[0].Login != "watching" {
		t.Fatalf("频道快照应已克隆，实际为 %#v", state.Schedule.Channels)
	}
	if state.Schedule.WantedGames[0].Name != "Game" {
		t.Fatalf("游戏快照应已克隆，实际为 %#v", state.Schedule.WantedGames)
	}
	if state.Settings.Proxy != "http://proxy.example.com:8080" {
		t.Fatalf("状态快照中的代理应脱敏，实际为 %q", state.Settings.Proxy)
	}
	if !state.UpdatedAt.Equal(stamp) {
		t.Fatalf("UpdatedAt 不匹配: %v", state.UpdatedAt)
	}
}

func TestRecordFailurePersistsLastError(t *testing.T) {
	t.Parallel()

	stamp := time.Date(2026, 4, 11, 12, 0, 0, 0, time.UTC)
	stateStore := &memoryStateStore{}
	application, err := New(Options{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		StateStore: stateStore,
		Now: func() time.Time {
			return stamp
		},
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	if err := application.RecordFailure(errors.New("boom")); err != nil {
		t.Fatalf("RecordFailure 返回错误: %v", err)
	}

	state := application.RuntimeState()
	if state.Healthy {
		t.Fatal("失败后 healthy 应为 false")
	}
	if state.LastError != "boom" {
		t.Fatalf("LastError 不匹配: %q", state.LastError)
	}
	if state.Running {
		t.Fatal("失败后 running 应为 false")
	}
	if !state.UpdatedAt.Equal(stamp) {
		t.Fatalf("UpdatedAt 不匹配: %v", state.UpdatedAt)
	}
}

func TestStateSavesAreSerialized(t *testing.T) {
	t.Parallel()

	store := &concurrencyCheckingStateStore{}
	application, err := New(Options{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		StateStore: store,
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	observation := Observation{
		Healthy: true,
	}
	observation.Settings = config.DefaultSettings()

	errCh := make(chan error, 2)
	start := make(chan struct{})
	go func() {
		<-start
		errCh <- application.UpdateObservation(observation)
	}()
	go func() {
		<-start
		errCh <- application.RecordFailure(errors.New("boom"))
	}()
	close(start)

	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("并发保存返回错误: %v", err)
		}
	}
	if store.concurrent {
		t.Fatal("状态写盘应串行执行")
	}
}

func TestDelayedStateSavePersistsCurrentState(t *testing.T) {
	t.Parallel()

	store := &memoryStateStore{}
	application, err := New(Options{StateStore: store})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	// 模拟旧 mutation 解锁后暂停，直到较新的失败状态保存完成才请求落盘
	resume := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		<-resume
		done <- application.saveState("保存延迟状态失败")
	}()
	if err := application.RecordFailure(errors.New("latest failure")); err != nil {
		close(resume)
		<-done
		t.Fatalf("RecordFailure 返回错误: %v", err)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatalf("延迟保存返回错误: %v", err)
	}

	if !runtimeStateEqual(store.state, application.RuntimeState()) {
		t.Fatalf("延迟保存覆盖了当前状态: persisted error=%q, current error=%q", store.state.LastError, application.RuntimeState().LastError)
	}
}

func TestRuntimeStateReadableWhileSaveBlocked(t *testing.T) {
	t.Parallel()

	store := &blockingStateStore{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	application, err := New(Options{StateStore: store})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- application.RecordFailure(errors.New("latest failure"))
	}()
	defer func() {
		close(store.release)
		if err := <-done; err != nil {
			t.Errorf("RecordFailure 返回错误: %v", err)
		}
	}()

	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("保存未开始")
	}
	read := make(chan RuntimeState, 1)
	go func() { read <- application.RuntimeState() }()
	select {
	case state := <-read:
		if state.LastError != "latest failure" {
			t.Fatalf("RuntimeState 未返回当前状态: %#v", state)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Save 阻塞时 RuntimeState 也被阻塞")
	}
}

type blockingStateStore struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingStateStore) Load() (RuntimeState, error) {
	return DefaultRuntimeState(), nil
}

func (s *blockingStateStore) Save(RuntimeState) error {
	close(s.entered)
	<-s.release
	return nil
}

func TestUpdateObservationHeartbeatTriggersPeriodicSave(t *testing.T) {
	t.Parallel()

	store := &countingStateStore{}
	application, err := New(Options{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		StateStore: store,
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	observation := Observation{Healthy: true, Heartbeat: time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)}
	if err := application.UpdateObservation(observation); err != nil {
		t.Fatalf("UpdateObservation 返回错误: %v", err)
	}
	saved := store.saveCount

	if err := application.UpdateObservation(observation); err != nil {
		t.Fatalf("UpdateObservation 返回错误: %v", err)
	}
	if store.saveCount != saved {
		t.Fatal("同一分钟内容不变不应重复落盘")
	}

	observation.Heartbeat = observation.Heartbeat.Add(time.Minute)
	if err := application.UpdateObservation(observation); err != nil {
		t.Fatalf("UpdateObservation 返回错误: %v", err)
	}
	if store.saveCount != saved+1 {
		t.Fatal("心跳跨分钟应触发一次落盘")
	}
}

func TestRuntimeStateEqualComparesTimeInstants(t *testing.T) {
	t.Parallel()

	fields := []struct {
		name string
		set  func(*RuntimeState, time.Time)
	}{
		{"LastStartedAt", func(s *RuntimeState, stamp time.Time) { s.LastStartedAt = stamp }},
		{"LastStoppedAt", func(s *RuntimeState, stamp time.Time) { s.LastStoppedAt = stamp }},
		{"HeartbeatAt", func(s *RuntimeState, stamp time.Time) { s.HeartbeatAt = stamp }},
		{"LastProgressAt", func(s *RuntimeState, stamp time.Time) { s.Schedule.LastProgressAt = stamp }},
		{"ErrorSince", func(s *RuntimeState, stamp time.Time) { s.Schedule.ErrorSince = stamp }},
	}
	stamp := time.Now()
	variants := []struct {
		name    string
		current time.Time
		next    time.Time
		equal   bool
	}{
		{"timezone", stamp.UTC(), stamp.In(time.FixedZone("UTC+8", 8*60*60)), true},
		{"monotonic", stamp, stamp.Round(0), true},
		{"changed", stamp, stamp.Add(time.Nanosecond), false},
		{"cleared", stamp, time.Time{}, false},
	}
	for _, field := range fields {
		for _, variant := range variants {
			t.Run(field.name+"/"+variant.name, func(t *testing.T) {
				current := DefaultRuntimeState()
				current.Schedule.Channels = []ChannelStatus{{ID: 1, Stream: &StreamStatus{Title: "Live"}}}
				current.Schedule.ActiveDrop = &DropStatus{ID: "drop"}
				next := current.clone()
				field.set(&current, variant.current)
				field.set(&next, variant.next)
				beforeCurrent, beforeNext := current.clone(), next.clone()
				if got := runtimeStateEqual(current, next); got != variant.equal {
					t.Fatalf("runtimeStateEqual = %v, want %v", got, variant.equal)
				}
				if !reflect.DeepEqual(current, beforeCurrent) || !reflect.DeepEqual(next, beforeNext) {
					t.Fatal("状态比较不应修改输入")
				}
			})
		}
	}
	current, next := DefaultRuntimeState(), DefaultRuntimeState()
	next.UpdatedAt = stamp
	if !runtimeStateEqual(current, next) {
		t.Fatal("UpdatedAt 不应参与状态比较")
	}
}

func TestUpdateObservationTimeRepresentationDoesNotSave(t *testing.T) {
	t.Parallel()

	fields := []struct {
		name string
		set  func(*Observation, time.Time)
	}{
		{"Heartbeat", func(o *Observation, stamp time.Time) { o.Heartbeat = stamp }},
		{"LastProgressAt", func(o *Observation, stamp time.Time) { o.Schedule.LastProgressAt = stamp }},
		{"ErrorSince", func(o *Observation, stamp time.Time) { o.Schedule.ErrorSince = stamp }},
	}
	for _, field := range fields {
		t.Run(field.name, func(t *testing.T) {
			store := &countingStateStore{}
			application, err := New(Options{StateStore: store})
			if err != nil {
				t.Fatalf("New 返回错误: %v", err)
			}
			stamp := time.Now()
			observation := Observation{Healthy: true}
			field.set(&observation, stamp)
			if err := application.UpdateObservation(observation); err != nil {
				t.Fatalf("UpdateObservation 返回错误: %v", err)
			}
			saved := store.saveCount
			for _, equivalent := range []time.Time{stamp.Round(0), stamp.UTC(), stamp.In(time.FixedZone("UTC+8", 8*60*60))} {
				field.set(&observation, equivalent)
				if err := application.UpdateObservation(observation); err != nil {
					t.Fatalf("UpdateObservation 返回错误: %v", err)
				}
				if store.saveCount != saved {
					t.Fatal("同一时刻的表示变化不应触发落盘")
				}
			}
			field.set(&observation, stamp.Add(time.Minute))
			if err := application.UpdateObservation(observation); err != nil {
				t.Fatalf("UpdateObservation 返回错误: %v", err)
			}
			if store.saveCount != saved+1 {
				t.Fatal("时间变化应触发一次落盘")
			}
		})
	}
}
