package watch

import (
	"slices"
	"testing"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/gql/gqltest"
	"twitchdropsminergo/internal/httpclient"
)

// partialErrorMessages 是几种会带回部分数据的错误，处理方式应相同
var partialErrorMessages = []string{"service error", "server error", "failed integrity check"}

// newPartialErrorTracker 跟踪在旧场次的频道 1，它现在播第 20 场，查询 operation 时 path 处出错
func newPartialErrorTracker(t *testing.T, operation, message, path string) *Tracker {
	t.Helper()
	tracker := newTestTracker(t, testTrackerOptions{
		gqlClient: gqltest.NewClient(t, func(request gql.Operation) gql.Response {
			response := gql.Response{Data: map[string]any{
				"user": map[string]any{
					"displayName": "One", "profileURL": "https://example.com",
					"stream":            map[string]any{"id": "20", "viewersCount": 9, "tags": []any{}},
					"broadcastSettings": map[string]any{"title": "New", "game": map[string]any{"id": "7", "displayName": "Rust"}},
				},
				"channel": map[string]any{"viewerDropCampaigns": []any{map[string]any{"id": "campaign-1", "game": map[string]any{"id": "7"}}}},
				"streamPlaybackAccessToken": map[string]any{
					"value": "token", "signature": "sig", "authorization": map[string]any{"isForbidden": false},
				},
			}}
			if request.OperationName == operation {
				response.Errors = []gql.ResponseError{gqltest.ErrorAt(message, path)}
			}
			return response
		}),
		httpClient: &fakeHTTPClient{callFunc: func(httpclient.Request) (httpclient.Response, error) {
			return httpclient.Response{StatusCode: 200, Body: []byte("#EXTM3U\nhttps://video.example/live.ts")}, nil
		}},
	})
	addChannel(tracker, domain.Channel{ID: 1, Login: "one", Stream: &domain.Stream{BroadcastID: 10, Game: &domain.Game{ID: 3}}})
	return tracker
}

func TestStreamInfoDependsOnlyOnUsedFields(t *testing.T) {
	t.Parallel()
	for path, updated := range map[string]bool{
		"user.profileURL":                true,
		"user.stream.tags":               true,
		"user":                           false,
		"user.stream":                    false,
		"user.stream.id":                 false,
		"user.broadcastSettings":         false,
		"user.broadcastSettings.game":    false,
		"user.broadcastSettings.game.id": false,
	} {
		for _, message := range partialErrorMessages {
			t.Run(path+"/"+message, func(t *testing.T) {
				t.Parallel()
				for name, sync := range map[string]func(*Tracker) error{
					"批量": func(tracker *Tracker) error { return tracker.SyncChannels(t.Context(), 1) },
					"单个": func(tracker *Tracker) error { _, err := tracker.SyncChannel(t.Context(), 1); return err },
				} {
					tracker := newPartialErrorTracker(t, "VideoPlayerStreamInfoOverlayChannel", message, path)
					err := sync(tracker)
					channel, _ := tracker.Channel(1)
					if channel.Stream == nil || (channel.Stream.BroadcastID == 20) != updated || (err == nil) != updated {
						t.Fatalf("%s查询的结果不匹配: updated=%t stream=%+v err=%v", name, updated, channel.Stream, err)
					}
				}
			})
		}
	}
}

// 已下播的频道没有正在播的游戏，游戏没查到不影响下线
func TestOfflineChannelDoesNotNeedGame(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"user.broadcastSettings", "user.broadcastSettings.game", "user.broadcastSettings.game.id"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			for name, sync := range map[string]func(*Tracker) error{
				"批量": func(tracker *Tracker) error { return tracker.SyncChannels(t.Context(), 1) },
				"单个": func(tracker *Tracker) error { _, err := tracker.SyncChannel(t.Context(), 1); return err },
			} {
				tracker := newTestTracker(t, testTrackerOptions{gqlClient: gqltest.NewClient(t, func(gql.Operation) gql.Response {
					return gql.Response{
						Data: map[string]any{
							"user":    map[string]any{"stream": nil, "broadcastSettings": map[string]any{"game": map[string]any{"id": "7"}}},
							"channel": map[string]any{"viewerDropCampaigns": nil},
						},
						Errors: []gql.ResponseError{gqltest.ErrorAt("server error", path)},
					}
				})})
				addChannel(tracker, domain.Channel{ID: 1, Login: "one", Stream: &domain.Stream{BroadcastID: 10, Game: &domain.Game{ID: 7}}})

				err := sync(tracker)
				if channel, _ := tracker.Channel(1); channel.Stream != nil || err != nil {
					t.Fatalf("%s查询应得到已下播: stream=%+v err=%v", name, channel.Stream, err)
				}
			}
		})
	}
}

func TestOfferedCampaignsDependOnlyOnUsedFields(t *testing.T) {
	t.Parallel()
	for path, known := range map[string]bool{
		"channel.viewerDropCampaigns.0.game": true,
		"channel":                            false,
		"channel.viewerDropCampaigns":        false,
		"channel.viewerDropCampaigns.0":      false,
		"channel.viewerDropCampaigns.0.id":   false,
	} {
		for _, message := range partialErrorMessages {
			t.Run(path+"/"+message, func(t *testing.T) {
				t.Parallel()
				for name, sync := range map[string]func(*Tracker) error{
					"批量": func(tracker *Tracker) error { return tracker.SyncChannels(t.Context(), 1) },
					"单个": func(tracker *Tracker) error { _, err := tracker.SyncChannel(t.Context(), 1); return err },
				} {
					tracker := newPartialErrorTracker(t, "DropsHighlightService_AvailableDrops", message, path)
					if err := sync(tracker); err != nil {
						t.Fatalf("%s查询不应失败: %v", name, err)
					}
					var want []string
					if known {
						want = []string{"campaign-1"}
					}
					channel, _ := tracker.Channel(1)
					if channel.Stream == nil || !slices.Equal(channel.Stream.OfferedCampaignIDs, want) || (channel.Stream.OfferedCampaignIDs != nil) != known {
						t.Fatalf("%s查询的可推进活动不匹配: want=%#v stream=%+v", name, want, channel.Stream)
					}
				}
			})
		}
	}
}

func TestHeartbeatDependsOnlyOnUsedTokenFields(t *testing.T) {
	t.Parallel()
	for path, usable := range map[string]bool{
		"streamPlaybackAccessToken.authorization": true,
		"streamPlaybackAccessToken":               false,
		"streamPlaybackAccessToken.value":         false,
		"streamPlaybackAccessToken.signature":     false,
	} {
		for _, message := range partialErrorMessages {
			t.Run(path+"/"+message, func(t *testing.T) {
				t.Parallel()
				tracker := newPartialErrorTracker(t, "PlaybackAccessToken", message, path)
				if played, err := tracker.SendWatch(t.Context(), 1); played != usable || (err == nil) != usable {
					t.Fatalf("心跳结果不匹配: want=%t played=%t err=%v", usable, played, err)
				}
			})
		}
	}
}
