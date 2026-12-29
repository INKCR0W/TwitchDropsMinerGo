package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/inventory"
	"twitchdropsminergo/internal/pubsub"
	"twitchdropsminergo/internal/scheduler"
)

var errTwitchDown = errors.New("请求 Twitch 超时")

// claimReply 是领取接口的一次答复
type claimReply struct {
	rewards map[string]any
	err     error
}

var (
	claimGranted  = claimReply{rewards: map[string]any{"status": "ELIGIBLE_FOR_ALL", "dropType": map[string]any{"id": "ready"}}}
	claimWithheld = claimReply{rewards: map[string]any{"status": "ELIGIBLE_FOR_ALL", "dropType": map[string]any{"id": ""}}}
	claimFailed   = claimReply{err: errTwitchDown}
)

// miningBackend 模拟只有一个限定频道活动的 Twitch，播放成功就按观看时长计分钟。
// 设了 claimReplies 时另有一个看满未领的掉宝，按顺序答复领取，最后一个答复一直重复
type miningBackend struct {
	mu            sync.Mutex
	noCampaign    bool
	playbackFails bool
	refreshFails  bool
	watched       time.Duration
	claimReplies  []claimReply
	claimed       bool
	claimableTo   time.Time
	acl           []domain.Channel
	state         app.RuntimeState
}

// startMining 运行真实的调度服务和状态同步，直到测试结束
func startMining(t *testing.T, backend *miningBackend, stallMinutes int) *scheduler.Scheduler {
	t.Helper()
	settings := config.DefaultSettings()
	settings.PriorityMode = config.EndingSoonest
	settings.WatchStallMinutes = stallMinutes
	login := stubAuthSnapshotProvider{snapshot: auth.Snapshot{UserID: 42}}
	service, err := scheduler.New(scheduler.Options{
		Settings: settings, Refresher: backend, Tracker: backend, PubSub: silentPubSub{}, GQLClient: backend, AuthState: login,
	})
	if err != nil {
		t.Fatal(err)
	}
	application, err := app.New(app.Options{StateStore: miningStateStore{backend}})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runService(ctx, cancel,
			namedRunner{name: "应用状态持久化", runner: application},
			namedRunner{name: "调度服务", runner: service},
			namedRunner{name: "本地状态同步", runner: newLocalStateSync(application, login, service)},
		)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("服务返回错误: %v", err)
		}
	})
	return service
}

func (b *miningBackend) change(apply func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	apply()
}

// healthAfter 经过一段时间后按状态文件做健康检查，返回原因，健康时为空
func (b *miningBackend) healthAfter(elapsed time.Duration) string {
	time.Sleep(elapsed)
	synctest.Wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := healthcheckState(b.state, time.Now()); err != nil {
		return err.Error()
	}
	return ""
}

func (b *miningBackend) Refresh(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refreshFails {
		return inventory.Snapshot{}, errTwitchDown
	}
	if b.noCampaign {
		return inventory.Snapshot{}, nil
	}
	campaign, err := domain.NewCampaign(domain.CampaignSpec{
		ID: "campaign", Name: "Campaign", Game: domain.Game{ID: 1, Name: "Rust"}, Linked: true, Status: "ACTIVE",
		StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(72 * time.Hour),
		AllowedChannels: []domain.Channel{{ID: 1, Login: "first"}, {ID: 2, Login: "second"}},
		Drops: []domain.TimedDropSpec{{
			ID: "drop", Name: "Drop", Benefits: []domain.Benefit{{ID: "benefit", Name: "Reward", Type: domain.BenefitTypeDirectEntitlement}},
			StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(72 * time.Hour),
			RealCurrentMinutes: int(b.watched.Minutes()), RequiredMinutes: 1440,
		}},
	})
	if err != nil {
		return inventory.Snapshot{}, err
	}
	snapshot := inventory.Snapshot{
		Inventory: []*domain.DropsCampaign{campaign},
		Campaigns: map[string]*domain.DropsCampaign{campaign.ID: campaign},
		Drops:     map[string]*domain.TimedDrop{"drop": campaign.Drop("drop")},
	}
	if len(b.claimReplies) == 0 {
		return snapshot, nil
	}

	// 活动结束后 24 小时内仍可领取
	endsAt := b.claimableTo.Add(-24 * time.Hour)
	ended, err := domain.NewCampaign(domain.CampaignSpec{
		ID: "ended", Name: "Ended", Game: domain.Game{ID: 2, Name: "Apex"}, Linked: true, Status: "EXPIRED",
		StartsAt: endsAt.Add(-time.Hour), EndsAt: endsAt,
		Drops: []domain.TimedDropSpec{{
			ID: "ready", Name: "Facemask", ClaimID: "instance", IsClaimed: b.claimed,
			StartsAt: endsAt.Add(-time.Hour), EndsAt: endsAt, RealCurrentMinutes: 30, RequiredMinutes: 30,
		}},
	})
	if err != nil {
		return inventory.Snapshot{}, err
	}
	snapshot.Inventory = append(snapshot.Inventory, ended)
	snapshot.Campaigns[ended.ID] = ended
	snapshot.Drops["ready"] = ended.Drop("ready")
	return snapshot, nil
}

func (b *miningBackend) Do(_ context.Context, operation gql.Operation) (gql.Response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if operation.OperationName == "DropsPage_ClaimDropRewards" {
		reply := b.claimReplies[0]
		if len(b.claimReplies) > 1 {
			b.claimReplies = b.claimReplies[1:]
		}
		return gql.Response{Data: map[string]any{"claimDropRewards": reply.rewards}}, reply.err
	}
	return gql.Response{Data: map[string]any{"currentUser": map[string]any{"dropCurrentSession": map[string]any{
		"dropID": "drop", "currentMinutesWatched": int(b.watched.Minutes()),
	}}}}, nil
}

func (b *miningBackend) DoBatch(context.Context, []gql.Operation) ([]gql.BatchResult, error) {
	return nil, errors.New("限定频道的活动不应查询目录")
}

func (b *miningBackend) SendWatch(context.Context, int64) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.playbackFails {
		return false, errTwitchDown
	}
	b.watched += scheduler.DefaultWatchInterval
	return true, nil
}

func (b *miningBackend) SetACLChannels(channels []domain.Channel) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.acl = nil
	for _, channel := range channels {
		channel.ACLBased = true
		channel.Stream = &domain.Stream{BroadcastID: channel.ID, Game: &domain.Game{ID: 1, Name: "Rust"}, DropsEnabled: true}
		b.acl = append(b.acl, channel)
	}
}

func (b *miningBackend) RemoveChannel(channelID int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.acl = slices.DeleteFunc(slices.Clone(b.acl), func(channel domain.Channel) bool { return channel.ID == channelID })
}

func (b *miningBackend) Channels() []domain.Channel {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.acl)
}

func (b *miningBackend) Channel(channelID int64) (domain.Channel, bool) {
	channels := b.Channels()
	index := slices.IndexFunc(channels, func(channel domain.Channel) bool { return channel.ID == channelID })
	if index < 0 {
		return domain.Channel{}, false
	}
	return channels[index], true
}

func (*miningBackend) AddChannel(domain.Channel, time.Time)         {}
func (*miningBackend) SyncChannels(context.Context, ...int64) error { return nil }
func (*miningBackend) Close(context.Context) error                  { return nil }

func (*miningBackend) ProcessStreamState(context.Context, int64, json.RawMessage) error  { return nil }
func (*miningBackend) ProcessStreamUpdate(context.Context, int64, json.RawMessage) error { return nil }

type silentPubSub struct{}

func (silentPubSub) Start(context.Context) error      { return nil }
func (silentPubSub) AddTopics(...pubsub.Topic) error  { return nil }
func (silentPubSub) RemoveTopics(...string)           {}
func (silentPubSub) Stop(context.Context, bool) error { return nil }

type miningStateStore struct{ *miningBackend }

func (miningStateStore) Load() (app.RuntimeState, error) { return app.DefaultRuntimeState(), nil }

func (s miningStateStore) Save(state app.RuntimeState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
	return nil
}
