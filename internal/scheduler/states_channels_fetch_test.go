package scheduler

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

func TestHandleChannelsFetchAddsACLDirectoryAndTopics(t *testing.T) {
	t.Parallel()

	now := testTime()
	gameACL := domain.Game{ID: 10, Name: "ACL Game"}
	gameDir := domain.Game{ID: 20, Name: "Directory Game", SlugText: "directory-game"}

	tracker := newFakeTracker()
	tracker.syncChannelsFunc = func(ctx context.Context, channelIDs []int64) error {
		tracker.applyChannel(domain.Channel{
			ID:          10,
			Login:       "acl-channel",
			DisplayName: "ACL Channel",
			ACLBased:    true,
			Stream: &domain.Stream{
				BroadcastID:  100,
				Game:         &gameACL,
				Viewers:      50,
				DropsEnabled: true,
			},
		})
		return nil
	}

	gqlClient := &fakeGQLClient{
		doFunc: func(ctx context.Context, operation gql.Operation) (gql.Response, error) {
			if operation.OperationName != "DirectoryPage_Game" {
				return gql.Response{}, nil
			}
			return gql.Response{
				Data: map[string]any{
					"game": map[string]any{
						"streams": map[string]any{
							"edges": []any{
								map[string]any{
									"node": map[string]any{
										"id":           "200",
										"viewersCount": 77,
										"title":        "Live",
										"game": map[string]any{
											"id":          "20",
											"displayName": gameDir.Name,
											"slug":        gameDir.Slug(),
										},
										"broadcaster": map[string]any{
											"id":          "20",
											"login":       "directory-channel",
											"displayName": "Directory Channel",
										},
									},
								},
							},
						},
					},
				},
			}, nil
		},
	}

	pubsubManager := &fakePubSub{}
	scheduler := newTestScheduler(t, testSchedulerOptions{
		tracker:   tracker,
		pubsub:    pubsubManager,
		gqlClient: gqlClient,
	})
	scheduler.wantedGames = []domain.Game{gameACL, gameDir}
	scheduler.snapshot = snapshotFromCampaigns(
		mustCampaign(t, campaignSpec(now, "campaign-acl", gameACL, now.Add(-time.Hour), now.Add(time.Hour), []domain.Channel{
			{ID: 10, Login: "acl-channel", DisplayName: "ACL Channel", ACLBased: true},
		})),
		mustCampaign(t, campaignSpec(now, "campaign-starting-soon", gameDir, now.Add(30*time.Minute), now.Add(time.Hour), nil)),
	)

	next, err := scheduler.handleChannelsFetch(context.Background())
	if err != nil {
		t.Fatalf("handleChannelsFetch 返回错误: %v", err)
	}

	if _, ok := scheduler.tracker.Channel(10); !ok {
		t.Fatal("ACL 频道应被加入调度列表")
	}
	if channel, ok := scheduler.tracker.Channel(20); !ok || channel.Stream == nil || channel.Stream.Viewers != 77 {
		t.Fatalf("目录频道应被加入调度列表: %#v", channel)
	}
	if next != StateChannelSwitch {
		t.Fatalf("fetch 后应进入 CHANNEL_SWITCH: %s", next)
	}

	added := pubsubManager.subscribedKeys()
	expected := []string{
		"broadcast-settings-update.10",
		"broadcast-settings-update.20",
		"video-playback-by-id.10",
		"video-playback-by-id.20",
	}
	for _, key := range expected {
		if !slices.Contains(added, key) {
			t.Fatalf("缺少订阅 topic: %s, got=%#v", key, added)
		}
	}
}

func TestUnreadableDirectoryKeepsKnownChannels(t *testing.T) {
	t.Parallel()

	now := testTime()
	scheduler := newTestScheduler(t, testSchedulerOptions{
		gqlClient: &fakeGQLClient{doFunc: func(context.Context, gql.Operation) (gql.Response, error) {
			return gql.Response{}, nil
		}},
	})
	scheduler.wantedGames = []domain.Game{rust}
	scheduler.snapshot = snapshotFromCampaigns(mustCampaign(t, campaignsFor(rust)(now)[0]))
	trackChannels(scheduler, domain.Channel{ID: 1, Login: "one", Stream: &domain.Stream{Game: &rust, DropsEnabled: true}})

	if _, err := scheduler.handleChannelsFetch(t.Context()); err == nil || !strings.Contains(err.Error(), rust.Name) {
		t.Fatalf("应指出哪个游戏的目录无法解析: %v", err)
	}
	if channel := trackedChannel(scheduler, 1); !channel.Online() {
		t.Fatalf("无法解析时应保留已有频道: %+v", channel)
	}
}
