package scheduler

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/inventory"
	"twitchdropsminergo/internal/watch"
)

// 各种查询的耗时互不相同，避免恰好同时完成
const (
	directoryQueryDuration = 5 * time.Second
	batchQueryDuration     = 3 * time.Second
	singleQueryDuration    = 2 * time.Second
	requestTimeout         = 65 * time.Second
)

var (
	rust = domain.Game{ID: 1, Name: "Rust"}
	apex = domain.Game{ID: 2, Name: "Apex"}
)

// liveChannel 是查询时看到的频道状态，unlisted 表示没有排进目录前几名
type liveChannel struct {
	game          domain.Game
	viewers       int
	offline       bool
	unlisted      bool
	dropsDisabled bool
}

// channelBackend 模拟 Twitch 的库存、频道目录、直播信息和播放接口，驱动真实的频道跟踪器。
// 查询带回的是开始时的状态，登录名就是频道 ID
type channelBackend struct {
	campaigns       func(startedAt time.Time) []domain.CampaignSpec
	triggers        []time.Duration
	directoryOutage map[string]outage // 按游戏的 slug
	channelOutage   map[string]outage // 按登录名
	batchOutage     outage            // 直播信息的批量请求
	directoryHangs  outage            // 期间发出的目录请求等到超时才失败
	directoryDelay  time.Duration     // 目录请求额外的耗时
	reportsOffers   bool              // 说明频道可推进的活动，否则按未知处理

	startedAt time.Time
	logs      *logBuffer
	pubsub    *fakePubSub

	largestDirectoryBatch int

	mu         sync.Mutex
	channels   map[int64]liveChannel
	heartbeats map[int64][]time.Duration
}

func (b *channelBackend) newScheduler(t *testing.T) *Scheduler {
	t.Helper()
	b.startedAt = time.Now()
	b.logs = &logBuffer{}
	b.pubsub = &fakePubSub{}
	b.heartbeats = make(map[int64][]time.Duration)
	return newTestScheduler(t, testSchedulerOptions{
		logger:    b.logs.logger(),
		settings:  config.Settings{PriorityMode: config.EndingSoonest, ConnectionQuality: 1},
		refresher: b,
		tracker:   newWatchTracker(t, b, playbackServer{b}),
		pubsub:    b.pubsub,
		gqlClient: b,
		now:       time.Now,
	})
}

func newWatchTracker(t *testing.T, gqlClient watch.GQLClient, httpClient watch.HTTPClient) *watch.Tracker {
	t.Helper()
	tracker, err := watch.NewTracker(watch.Options{GQLClient: gqlClient, HTTPClient: httpClient, AuthState: &fakeAuthState{}})
	if err != nil {
		t.Fatalf("NewTracker 返回错误: %v", err)
	}
	return tracker
}

func (b *channelBackend) elapsed() time.Duration {
	return time.Since(b.startedAt)
}

func (b *channelBackend) update(channelID int64, change func(*liveChannel)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	channel := b.channels[channelID]
	change(&channel)
	b.channels[channelID] = channel
}

// maxHeartbeatGap 返回一段时间内频道相邻两次心跳的最大间隔，首尾也算在内
func (b *channelBackend) maxHeartbeatGap(channelID int64, from, to time.Duration) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	maxGap, last := time.Duration(0), from
	for _, sentAt := range append(slices.Clone(b.heartbeats[channelID]), to) {
		if from <= sentAt && sentAt <= to {
			maxGap, last = max(maxGap, sentAt-last), sentAt
		}
	}
	return maxGap
}

func (b *channelBackend) activeCampaigns() []domain.CampaignSpec {
	return slices.DeleteFunc(b.campaigns(b.startedAt), func(spec domain.CampaignSpec) bool { return !spec.EndsAt.After(time.Now()) })
}

func (b *channelBackend) startedCampaigns() []any {
	started := make([]any, 0)
	for _, spec := range b.activeCampaigns() {
		if !spec.StartsAt.After(time.Now()) {
			started = append(started, map[string]any{"id": spec.ID})
		}
	}
	return started
}

func (b *channelBackend) Refresh(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
	campaigns := make([]*domain.DropsCampaign, 0)
	for _, spec := range b.activeCampaigns() {
		spec.Drops[0].RequiredMinutes = 1440
		spec.Drops[0].RealCurrentMinutes = int(b.elapsed().Minutes())
		campaign, err := domain.NewCampaign(spec)
		if err != nil {
			return inventory.Snapshot{}, err
		}
		campaigns = append(campaigns, campaign)
	}
	snapshot := snapshotFromCampaigns(campaigns...)
	for _, trigger := range b.triggers {
		snapshot.MaintenanceTriggers = append(snapshot.MaintenanceTriggers, b.startedAt.Add(trigger))
	}
	return snapshot, nil
}

func (b *channelBackend) Do(ctx context.Context, operation gql.Operation) (gql.Response, error) {
	result := b.reply(operation)
	if err := sleepContext(ctx, singleQueryDuration); err != nil {
		return gql.Response{}, err
	}
	return result.Response, result.Err
}

func (b *channelBackend) DoBatch(ctx context.Context, operations []gql.Operation) ([]gql.BatchResult, error) {
	if operations[0].OperationName == "DirectoryPage_Game" {
		return b.listDirectories(ctx, operations)
	}
	return b.replyBatch(ctx, operations, batchQueryDuration, b.batchOutage.activeAt(b.elapsed()))
}

func (b *channelBackend) listDirectories(ctx context.Context, operations []gql.Operation) ([]gql.BatchResult, error) {
	b.largestDirectoryBatch = max(b.largestDirectoryBatch, len(operations))
	if b.directoryHangs.activeAt(b.elapsed()) {
		return b.replyBatch(ctx, operations, requestTimeout, true)
	}
	return b.replyBatch(ctx, operations, directoryQueryDuration+b.directoryDelay, false)
}

func (b *channelBackend) replyBatch(ctx context.Context, operations []gql.Operation, duration time.Duration, failing bool) ([]gql.BatchResult, error) {
	results := make([]gql.BatchResult, 0, len(operations))
	for _, operation := range operations {
		results = append(results, b.reply(operation))
	}
	if err := sleepContext(ctx, duration); err != nil {
		return nil, err
	}
	if failing {
		return nil, errOutage
	}
	return results, nil
}

func (b *channelBackend) reply(operation gql.Operation) gql.BatchResult {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch operation.OperationName {
	case "DirectoryPage_Game":
		options := operation.Variables["options"].(map[string]any)
		return b.listChannels(operation.Variables["slug"].(string), len(options["systemFilters"].([]any)) > 0)
	case "VideoPlayerStreamInfoOverlayChannel":
		login := operation.Variables["channel"].(string)
		if b.channelOutage[login].activeAt(b.elapsed()) {
			return gql.BatchResult{Err: errOutage}
		}
		channelID, _ := strconv.ParseInt(login, 10, 64)
		channel := b.channels[channelID]
		user := map[string]any{"displayName": login, "stream": nil}
		if !channel.offline {
			user["stream"] = map[string]any{"id": login, "viewersCount": channel.viewers}
			user["broadcastSettings"] = map[string]any{"game": gameData(channel.game)}
		}
		return gql.BatchResult{Response: gql.Response{Data: map[string]any{"user": user}}}
	case "DropCurrentSessionContext":
		channelID, _ := strconv.ParseInt(operation.Variables["channelID"].(string), 10, 64)
		for _, spec := range b.activeCampaigns() {
			if spec.Game == b.channels[channelID].game {
				return gql.BatchResult{Response: gql.Response{Data: map[string]any{"currentUser": map[string]any{"dropCurrentSession": map[string]any{
					"dropID": spec.Drops[0].ID, "currentMinutesWatched": int(b.elapsed().Minutes()),
				}}}}}
			}
		}
		return gql.BatchResult{Response: gql.Response{Data: map[string]any{"currentUser": nil}}}
	case "PlaybackAccessToken":
		return gql.BatchResult{Response: gql.Response{Data: map[string]any{"streamPlaybackAccessToken": map[string]any{"value": "token", "signature": "sig"}}}}
	default:
		channel := map[string]any{}
		if b.reportsOffers {
			channel["viewerDropCampaigns"] = b.startedCampaigns()
		}
		return gql.BatchResult{Response: gql.Response{Data: map[string]any{"channel": channel}}}
	}
}

func (b *channelBackend) listChannels(slug string, dropsOnly bool) gql.BatchResult {
	if b.directoryOutage[slug].activeAt(b.elapsed()) {
		return gql.BatchResult{Err: errOutage}
	}
	edges := make([]any, 0)
	for channelID, channel := range b.channels {
		if channel.game.Slug() != slug || channel.offline || channel.unlisted || (dropsOnly && channel.dropsDisabled) {
			continue
		}
		id := strconv.FormatInt(channelID, 10)
		edges = append(edges, map[string]any{"node": map[string]any{
			"id":           id,
			"viewersCount": channel.viewers,
			"game":         gameData(channel.game),
			"broadcaster":  map[string]any{"id": id, "login": id, "displayName": id},
		}})
	}
	return gql.BatchResult{Response: gql.Response{Data: map[string]any{"game": map[string]any{"streams": map[string]any{"edges": edges}}}}}
}

func gameData(game domain.Game) map[string]any {
	return map[string]any{"id": strconv.FormatInt(game.ID, 10), "displayName": game.Name}
}

// playbackServer 提供播放列表，请求视频分片算一次心跳，频道不在播时返回 404
type playbackServer struct{ *channelBackend }

func (p playbackServer) Do(_ context.Context, request httpclient.Request) (httpclient.Response, error) {
	_, path, _ := strings.Cut(request.URL, "/hls/")
	login, _, _ := strings.Cut(cmp.Or(path, strings.TrimPrefix(request.URL, "https://video.example/")), ".")
	channelID, _ := strconv.ParseInt(login, 10, 64)

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.channels[channelID].offline {
		return httpclient.Response{StatusCode: http.StatusNotFound}, nil
	}
	if request.Method == http.MethodHead {
		p.heartbeats[channelID] = append(p.heartbeats[channelID], p.elapsed())
	}
	return httpclient.Response{StatusCode: http.StatusOK, Body: []byte("#EXTM3U\nhttps://video.example/" + login + ".ts")}, nil
}
