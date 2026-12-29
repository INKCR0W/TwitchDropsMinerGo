package watch

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/gql/gqltest"
)

// newFailingStreamTracker 跟踪在线频道 1 和 2，查询频道 1 的直播信息时返回 failure
func newFailingStreamTracker(t *testing.T, failure gql.Response) *Tracker {
	t.Helper()

	tracker := newTestTracker(t, testTrackerOptions{gqlClient: gqltest.NewClient(t, func(operation gql.Operation) gql.Response {
		if operation.OperationName == "DropsHighlightService_AvailableDrops" {
			return gql.Response{Data: map[string]any{"channel": map[string]any{"viewerDropCampaigns": []any{}}}}
		}
		if operation.Variables["channel"] == "broken" {
			return failure
		}
		return gql.Response{Data: map[string]any{"user": map[string]any{
			"displayName":       "Normal",
			"stream":            map[string]any{"id": "20", "viewersCount": 99},
			"broadcastSettings": map[string]any{"title": "New"},
		}}}
	})})
	for id, login := range map[int64]string{1: "broken", 2: "normal"} {
		addChannel(tracker, domain.Channel{ID: id, Login: login, Stream: &domain.Stream{BroadcastID: 10, Viewers: 5, Title: "Old"}})
	}
	return tracker
}

func TestStreamInfoErrorKeepsChannelState(t *testing.T) {
	t.Parallel()

	for name, failure := range map[string]gql.Response{
		"用户 server error": {
			Data:   map[string]any{"user": nil},
			Errors: []gql.ResponseError{{Message: "server error", Path: []any{"user"}}},
		},
		"用户 service error": serviceErrorOnUser(),
		"直播 server error": {
			Data:   map[string]any{"user": map[string]any{"displayName": "Broken", "stream": nil, "broadcastSettings": map[string]any{}}},
			Errors: []gql.ResponseError{{Message: "server error", Path: []any{"user", "stream"}}},
		},
		"频道设置 server error": {
			Data: map[string]any{"user": map[string]any{
				"displayName": "Broken", "stream": map[string]any{"id": "11", "viewersCount": 6}, "broadcastSettings": nil,
			}},
			Errors: []gql.ResponseError{{Message: "server error", Path: []any{"user", "broadcastSettings"}}},
		},
	} {
		assertUnchanged := func(t *testing.T, tracker *Tracker) {
			t.Helper()
			channel, _ := tracker.Channel(1)
			if channel.Stream == nil || channel.Stream.BroadcastID != 10 || channel.Stream.Title != "Old" {
				t.Fatalf("查询出错的频道应保留原状态: %+v", channel.Stream)
			}
		}

		t.Run("批量/"+name, func(t *testing.T) {
			t.Parallel()
			tracker := newFailingStreamTracker(t, failure)

			if err := tracker.SyncChannels(t.Context(), 1, 2); err != nil {
				t.Fatalf("单个频道出错不应使整批失败: %v", err)
			}
			assertUnchanged(t, tracker)
			if channel, _ := tracker.Channel(1); channel.PendingStream || tracker.channels[1].cancelRecheck == nil {
				t.Fatalf("没查到的频道应稍后复核，但不是待上线: %+v", channel)
			}
			if channel, _ := tracker.Channel(2); channel.Stream == nil || channel.Stream.BroadcastID != 20 || tracker.channels[2].cancelRecheck != nil {
				t.Fatalf("其他频道应正常更新: %+v", channel)
			}

			addChannel(tracker, domain.Channel{ID: 1, Login: "broken", Stream: &domain.Stream{BroadcastID: 11}})
			if channel, _ := tracker.Channel(1); channel.Stream.BroadcastID != 11 || tracker.channels[1].cancelRecheck != nil {
				t.Fatalf("之后的目录结果应照常采信并结束复核: %+v", channel.Stream)
			}
		})

		t.Run("单个/"+name, func(t *testing.T) {
			t.Parallel()
			tracker := newFailingStreamTracker(t, failure)

			if _, err := tracker.SyncChannel(t.Context(), 1); err == nil {
				t.Fatal("查询出错应返回错误")
			}
			assertUnchanged(t, tracker)
		})
	}
}

func TestSyncChannelsToleratesFailureOfWholeBatch(t *testing.T) {
	t.Parallel()

	tracker := newFailingStreamTracker(t, serviceErrorOnUser())
	tracker.batchSize = 1

	if err := tracker.SyncChannels(t.Context(), 2, 1); err != nil {
		t.Fatalf("还有频道查到时不应失败: %v", err)
	}
	if channel, _ := tracker.Channel(2); channel.Stream == nil || channel.Stream.BroadcastID != 20 {
		t.Fatalf("其他频道应正常更新: %+v", channel.Stream)
	}
}

func TestSyncChannelsFailsWhenNoChannelIsFound(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, testTrackerOptions{gqlClient: gqltest.NewClient(t, func(gql.Operation) gql.Response {
		return serviceErrorOnUser()
	})})
	tracker.batchSize = 2
	for id := range int64(3) {
		addChannel(tracker, domain.Channel{ID: id + 1, Login: "online", Stream: &domain.Stream{BroadcastID: 10}})
	}

	if err := tracker.SyncChannels(t.Context(), 1, 2, 3); err == nil || !strings.Contains(err.Error(), "service error (user)") {
		t.Fatalf("频道一个都没查到应返回错误并说明原因，实际为 %v", err)
	}
	for id := range int64(3) {
		if channel, _ := tracker.Channel(id + 1); channel.Stream == nil || channel.Stream.BroadcastID != 10 || tracker.channels[id+1].cancelRecheck != nil {
			t.Fatalf("频道 %d 应保留原状态，由调用方重试: %+v", id+1, channel)
		}
	}
}

func TestSyncChannelsKeepsOnlineWhenOfferedCampaignsAreUnknown(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, testTrackerOptions{gqlClient: gqltest.NewClient(t, func(operation gql.Operation) gql.Response {
		switch {
		case operation.OperationName != "DropsHighlightService_AvailableDrops":
			return gql.Response{Data: map[string]any{"user": map[string]any{"stream": map[string]any{"id": "20"}}}}
		case operation.Variables["channelID"] == "1":
			return gql.Response{
				Data:   map[string]any{"channel": nil},
				Errors: []gql.ResponseError{{Message: "server error", Path: []any{"channel"}}},
			}
		default:
			return gql.Response{Data: map[string]any{"channel": map[string]any{"viewerDropCampaigns": []any{map[string]any{"id": "campaign-1"}}}}}
		}
	})})
	for id := range int64(2) {
		addChannel(tracker, domain.Channel{ID: id + 1, Login: "online"})
	}

	if err := tracker.SyncChannels(t.Context(), 1, 2); err != nil {
		t.Fatalf("SyncChannels 返回错误: %v", err)
	}
	if channel, _ := tracker.Channel(1); channel.Stream == nil || channel.Stream.OfferedCampaignIDs != nil {
		t.Fatalf("没查到可推进的活动时应保持在线并当作未知: %+v", channel.Stream)
	}
	if channel, _ := tracker.Channel(2); channel.Stream == nil || !slices.Equal(channel.Stream.OfferedCampaignIDs, []string{"campaign-1"}) {
		t.Fatalf("其他频道应记录可推进的活动: %+v", channel.Stream)
	}
}

func serviceErrorOnUser() gql.Response {
	return gql.Response{
		Data:   map[string]any{"user": nil},
		Errors: []gql.ResponseError{{Message: "service error", Path: []any{"user"}}},
	}
}

func TestSyncChannelWarnsWhenOfferedCampaignsAreMissing(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, testTrackerOptions{gqlClient: gqltest.NewClient(t, func(operation gql.Operation) gql.Response {
		if operation.OperationName == "DropsHighlightService_AvailableDrops" {
			return gql.Response{
				Data:   map[string]any{"channel": nil},
				Errors: []gql.ResponseError{{Message: "service error", Path: []any{"channel"}}},
			}
		}
		return gql.Response{Data: map[string]any{"user": map[string]any{"stream": map[string]any{"id": "20"}}}}
	})})
	var logs bytes.Buffer
	tracker.logger = slog.New(slog.NewTextHandler(&logs, nil))
	addChannel(tracker, domain.Channel{ID: 1, Login: "one"})

	if online, err := tracker.SyncChannel(t.Context(), 1); err != nil || !online {
		t.Fatalf("查不到可推进的活动时应保留在线状态: online=%t err=%v", online, err)
	}
	if channel, _ := tracker.Channel(1); channel.Stream == nil || channel.Stream.OfferedCampaignIDs != nil {
		t.Fatalf("可推进的活动应为未知: %+v", channel.Stream)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "service error (channel)") {
		t.Fatalf("应告警并说明原因: %s", logs.String())
	}
}
