package watch

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

// 在线频道的直播信息和可推进活动分两步查，单频道查询的每一步都比整次批量同步慢，避免同时完成
const (
	batchQueryDuration  = 5 * time.Second
	batchSyncDuration   = 2 * batchQueryDuration
	singleStepDuration  = batchSyncDuration + batchQueryDuration
	singleQueryDuration = 2 * singleStepDuration
)

// liveChannel 模拟一个正在直播的频道，查询带回的是查询开始时的游戏
type liveChannel struct {
	game          atomic.Value
	singleFailing atomic.Bool
	singleQueries atomic.Int32
}

func (c *liveChannel) reply(operation gql.Operation) gql.Response {
	if operation.OperationName == "DropsHighlightService_AvailableDrops" {
		return gql.Response{Data: map[string]any{"channel": nil}}
	}
	return gql.Response{Data: map[string]any{"user": map[string]any{
		"stream":            map[string]any{"id": "10"},
		"broadcastSettings": map[string]any{"game": map[string]any{"displayName": c.game.Load()}},
	}}}
}

func (c *liveChannel) Do(ctx context.Context, operation gql.Operation) (gql.Response, error) {
	response := c.reply(operation)
	if operation.OperationName != "DropsHighlightService_AvailableDrops" {
		c.singleQueries.Add(1)
	}
	if err := sleepContext(ctx, singleStepDuration); err != nil {
		return gql.Response{}, err
	}
	if c.singleFailing.Load() {
		return gql.Response{}, errors.New("请求超时")
	}
	return response, nil
}

func (c *liveChannel) DoBatch(ctx context.Context, operations []gql.Operation) ([]gql.BatchResult, error) {
	results := make([]gql.BatchResult, len(operations))
	for index, operation := range operations {
		results[index].Response = c.reply(operation)
	}
	return results, sleepContext(ctx, batchQueryDuration)
}

func (c *liveChannel) changeGame(t *testing.T, tracker *Tracker, game string) {
	t.Helper()
	c.game.Store(game)
	if err := tracker.ProcessStreamUpdate(t.Context(), 1, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("ProcessStreamUpdate 返回错误: %v", err)
	}
}

// newLiveChannelTracker 跟踪频道 1，本地和实际状态都是正在直播 Old
func newLiveChannelTracker(t *testing.T) (*Tracker, *liveChannel) {
	t.Helper()
	live := &liveChannel{}
	live.game.Store("Old")
	tracker := newTestTracker(t, testTrackerOptions{gqlClient: live})
	tracker.AddChannel(domain.Channel{ID: 1, Login: "live", Stream: &domain.Stream{BroadcastID: 10, Game: &domain.Game{Name: "Old"}}})
	return tracker, live
}

func assertTrackedGame(t *testing.T, tracker *Tracker, game string, pending bool) {
	t.Helper()
	synctest.Wait()
	channel, _ := tracker.Channel(1)
	if current := channel.CurrentGame(); current == nil || current.Name != game || channel.PendingStream != pending {
		t.Fatalf("期望游戏为 %s、待复核为 %t，实际为 %+v、%t", game, pending, current, channel.PendingStream)
	}
}

func syncLiveChannel(t *testing.T, tracker *Tracker) {
	if err := tracker.SyncChannels(t.Context(), 1); err != nil {
		t.Errorf("SyncChannels 返回错误: %v", err)
	}
}

// startSlowQuery 开始一次单频道查询，结果在 singleQueryDuration 后返回
func startSlowQuery(t *testing.T, tracker *Tracker) {
	go func() { _, _ = tracker.SyncChannel(t.Context(), 1) }()
	synctest.Wait()
}

func goOffline(t *testing.T, tracker *Tracker) {
	t.Helper()
	if err := tracker.ProcessStreamState(t.Context(), 1, json.RawMessage(`{"type":"stream-down"}`)); err != nil {
		t.Fatalf("ProcessStreamState 返回错误: %v", err)
	}
}
