package scheduler

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/inventory"
	"twitchdropsminergo/internal/pubsub"
)

type testSchedulerOptions struct {
	logger            *slog.Logger
	settings          config.Settings
	refresher         InventoryRefresher
	tracker           WatchTracker
	pubsub            *fakePubSub
	gqlClient         GQLClient
	authState         AuthState
	rewardProgress    RewardProgressStore
	watchProgress     WatchProgressStore
	now               func() time.Time
	sleep             func(context.Context, time.Duration) error
	watchInterval     time.Duration
	progressDelay     time.Duration
	maintenanceReload time.Duration
	errorRetryDelay   time.Duration
	rewardPruneGrace  time.Duration
}

// fakePubSub 保存当前订阅，push 只把事件送给订阅了的 topic
type fakePubSub struct {
	mu      sync.Mutex
	started int
	topics  map[string]pubsub.Topic
}

func (f *fakePubSub) Start(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started++
	return nil
}

func (f *fakePubSub) AddTopics(topics ...pubsub.Topic) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.topics == nil {
		f.topics = make(map[string]pubsub.Topic)
	}
	for _, topic := range topics {
		f.topics[topic.Key()] = topic
	}
	return nil
}

func (f *fakePubSub) RemoveTopics(keys ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range keys {
		delete(f.topics, key)
	}
}

func (f *fakePubSub) Stop(context.Context, bool) error {
	return nil
}

func (f *fakePubSub) subscribedKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.topics))
}

func (f *fakePubSub) push(t *testing.T, key string, message string) {
	t.Helper()
	f.mu.Lock()
	topic, ok := f.topics[key]
	f.mu.Unlock()
	if !ok {
		t.Fatalf("没有订阅 %s", key)
	}
	if err := topic.Handler()(t.Context(), pubsub.Event{Topic: topic, Message: json.RawMessage(message)}); err != nil {
		t.Fatalf("处理事件返回错误: %v", err)
	}
}

func newTestScheduler(t *testing.T, options testSchedulerOptions) *Scheduler {
	t.Helper()
	if options.settings.IsZero() {
		options.settings = config.DefaultSettings()
		options.settings.PriorityMode = config.EndingSoonest
	}

	refresher := options.refresher
	if refresher == nil {
		refresher = &fakeRefresher{}
	}

	tracker := options.tracker
	if tracker == nil {
		tracker = newFakeTracker()
	}

	pubsubManager := options.pubsub
	if pubsubManager == nil {
		pubsubManager = &fakePubSub{}
	}

	gqlClient := options.gqlClient
	if gqlClient == nil {
		gqlClient = &fakeGQLClient{}
	}

	authState := options.authState
	if authState == nil {
		authState = &fakeAuthState{snapshot: auth.Snapshot{UserID: 1}}
	}

	now := options.now
	if now == nil {
		now = testTime
	}

	scheduler, err := New(Options{
		Logger:            options.logger,
		Settings:          options.settings,
		Refresher:         refresher,
		Tracker:           tracker,
		PubSub:            pubsubManager,
		GQLClient:         gqlClient,
		AuthState:         authState,
		RewardProgress:    options.rewardProgress,
		WatchProgress:     options.watchProgress,
		Clock:             now,
		Sleep:             options.sleep,
		WatchInterval:     options.watchInterval,
		ProgressDelay:     options.progressDelay,
		MaintenanceReload: options.maintenanceReload,
		ErrorRetryDelay:   options.errorRetryDelay,
		RewardPruneGrace:  options.rewardPruneGrace,
	})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	return scheduler
}

// startScheduler 在当前 synctest 环境里运行调度器，直到测试结束
func startScheduler(t *testing.T, scheduler *Scheduler) *Scheduler {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(t.Context()) }()
	t.Cleanup(func() {
		stoppedAt := time.Now()
		if err := <-done; err != nil {
			t.Errorf("Run 返回错误: %v", err)
		}
		if waited := time.Since(stoppedAt); waited != 0 {
			t.Errorf("停机时应立即退出，实际等了 %s", waited)
		}
		if state := scheduler.StatusSnapshot().State; state != StateExit {
			t.Errorf("退出后状态应为 EXIT: %s", state)
		}
	})
	synctest.Wait()
	return scheduler
}

// requestedStep 返回主循环接下来会执行的步骤
func requestedStep(s *Scheduler) State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	step, _ := s.pending.next(time.Now())
	return step
}

func canWatch(s *Scheduler, channel domain.Channel) bool {
	_, watchable := s.bestChannel([]domain.Channel{channel})
	return watchable
}

// settleRounds 结算 elapsed 这么久的成功心跳
func settleRounds(t *testing.T, s *Scheduler, channel domain.Channel, elapsed time.Duration) {
	t.Helper()
	for range elapsed / s.watchInterval {
		s.settleRound(t.Context(), channel, true)
	}
}

// trackChannels 把频道放进调度器的跟踪器
func trackChannels(s *Scheduler, channels ...domain.Channel) {
	for _, channel := range channels {
		s.tracker.AddChannel(channel, s.now())
	}
}

func trackedChannel(s *Scheduler, channelID int64) domain.Channel {
	channel, _ := s.tracker.Channel(channelID)
	return channel
}

func mustCampaign(t *testing.T, spec domain.CampaignSpec) *domain.DropsCampaign {
	t.Helper()
	campaign, err := domain.NewCampaign(spec)
	if err != nil {
		t.Fatalf("NewCampaign 返回错误: %v", err)
	}
	return campaign
}

func snapshotFromCampaigns(campaigns ...*domain.DropsCampaign) inventory.Snapshot {
	snapshot := inventory.Snapshot{
		Inventory: make([]*domain.DropsCampaign, 0, len(campaigns)),
		Campaigns: make(map[string]*domain.DropsCampaign, len(campaigns)),
		Drops:     make(map[string]*domain.TimedDrop),
	}
	for _, campaign := range campaigns {
		if campaign == nil {
			continue
		}
		snapshot.Inventory = append(snapshot.Inventory, campaign)
		snapshot.Campaigns[campaign.ID] = campaign
		for _, drop := range campaign.Drops() {
			snapshot.Drops[drop.ID] = drop
		}
	}
	return snapshot
}

func campaignSpec(_ time.Time, id string, game domain.Game, startsAt time.Time, endsAt time.Time, allowed []domain.Channel) domain.CampaignSpec {
	return campaignSpecWithDrop(id, game, startsAt, endsAt, allowed, domain.TimedDropSpec{})
}

func campaignSpecWithDrop(id string, game domain.Game, startsAt time.Time, endsAt time.Time, allowed []domain.Channel, drop domain.TimedDropSpec) domain.CampaignSpec {
	if drop.ID == "" {
		drop.ID = id + "-drop"
	}
	if drop.Name == "" {
		drop.Name = id + "-drop"
	}
	if drop.StartsAt.IsZero() {
		drop.StartsAt = startsAt
	}
	if drop.EndsAt.IsZero() {
		drop.EndsAt = endsAt
	}
	if drop.RequiredMinutes == 0 {
		drop.RequiredMinutes = 30
	}
	if len(drop.Benefits) == 0 {
		drop.Benefits = []domain.Benefit{
			{ID: id + "-benefit", Name: id + "-reward", Type: domain.BenefitTypeDirectEntitlement},
		}
	}

	return domain.CampaignSpec{
		ID:              id,
		Name:            id,
		Game:            game,
		Linked:          true,
		Status:          "ACTIVE",
		StartsAt:        startsAt,
		EndsAt:          endsAt,
		AllowedChannels: allowed,
		Drops:           []domain.TimedDropSpec{drop},
	}
}

func testTime() time.Time {
	return time.Date(2026, 4, 11, 8, 0, 0, 0, time.UTC)
}
