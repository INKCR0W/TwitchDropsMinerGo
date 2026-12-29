package watch

import (
	"cmp"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

func TestStaleSyncResultDoesNotOverwriteReaddedChannel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, _ := newLiveChannelTracker(t)
		startSlowQuery(t, tracker)
		time.Sleep(time.Second)
		tracker.RemoveChannel(1)
		tracker.SetACLChannels([]domain.Channel{{ID: 1, Login: "new-streamer", DisplayName: "NewStreamer"}})

		time.Sleep(singleQueryDuration)
		synctest.Wait()
		if channel, _ := tracker.Channel(1); channel.Online() || channel.DisplayName != "NewStreamer" {
			t.Fatalf("加入之前开始的查询不应生效: %+v", channel)
		}
	})
}

func TestTrackerNotifiesChannelChangeHandler(t *testing.T) {
	t.Parallel()

	fakeGQL := &fakeGQLClient{
		doFunc: func(ctx context.Context, operation gql.Operation) (gql.Response, error) {
			return gql.Response{
				Data: map[string]any{
					"user": map[string]any{
						"id":          "90",
						"displayName": "Notify",
						"stream": map[string]any{
							"id":           "900",
							"viewersCount": 10,
						},
						"broadcastSettings": map[string]any{
							"title": "Live",
							"game": map[string]any{
								"id":          "9",
								"displayName": "Game",
							},
						},
					},
				},
			}, nil
		},
	}

	tracker := newTestTracker(t, testTrackerOptions{gqlClient: fakeGQL})
	addChannel(tracker, domain.Channel{ID: 90, Login: "notify"})

	changes := make(chan struct {
		before domain.Channel
		after  domain.Channel
	}, 2)
	tracker.SetChannelChangeHandler(func(before, after domain.Channel) {
		changes <- struct {
			before domain.Channel
			after  domain.Channel
		}{before: before, after: after}
	})

	if _, err := tracker.SyncChannel(context.Background(), 90); err != nil {
		t.Fatalf("SyncChannel 返回错误: %v", err)
	}

	first := <-changes
	if first.before.Stream != nil || first.after.Stream == nil {
		t.Fatalf("首次同步的前后状态不匹配: %#v", first)
	}

	if err := tracker.ProcessStreamState(context.Background(), 90, json.RawMessage(`{"type":"stream-down"}`)); err != nil {
		t.Fatalf("ProcessStreamState 返回错误: %v", err)
	}

	second := <-changes
	if second.before.Stream == nil || second.after.Stream != nil {
		t.Fatalf("下线通知的前后状态不匹配: %#v", second)
	}
}

func TestRecheckResultArrivingWithRemovalIsDropped(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var tracker *Tracker
		tracker = newTestTracker(t, testTrackerOptions{gqlClient: &fakeGQLClient{
			doFunc: func(context.Context, gql.Operation) (gql.Response, error) {
				tracker.RemoveChannel(1)
				return gql.Response{Data: map[string]any{"user": map[string]any{"stream": nil}}}, nil
			},
		}})
		addChannel(tracker, domain.Channel{ID: 1, Login: "one"})
		goOnline(t, tracker)

		time.Sleep(DefaultOnlineDelay)
		synctest.Wait()
		if channel, ok := tracker.Channel(1); ok {
			t.Fatalf("移除的频道不应再出现: %+v", channel)
		}
	})
}

func TestDirectoryKeepsOfferedCampaignsOfRestrictedChannel(t *testing.T) {
	t.Parallel()

	const knownBroadcast, knownGame = 100, 7
	for name, test := range map[string]struct {
		restricted          bool
		broadcastID, gameID int64
		wantKept            bool
	}{
		"限定频道仍在同一场直播": {restricted: true, broadcastID: knownBroadcast, gameID: knownGame, wantKept: true},
		"限定频道换了一场直播":  {restricted: true, broadcastID: 200, gameID: knownGame},
		"限定频道换了游戏":    {restricted: true, broadcastID: knownBroadcast, gameID: 8},
		"普通频道仍在同一场直播": {broadcastID: knownBroadcast, gameID: knownGame},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tracker := newTestTracker(t, testTrackerOptions{})
			addChannel(tracker, domain.Channel{ID: 1, Login: "one", DisplayName: "Old", Stream: &domain.Stream{
				BroadcastID: knownBroadcast, Game: &domain.Game{ID: knownGame}, OfferedCampaignIDs: []string{"campaign-1"},
			}})
			if test.restricted {
				tracker.SetACLChannels([]domain.Channel{{ID: 1, Login: "one"}})
			}
			listed := &domain.Stream{BroadcastID: test.broadcastID, Game: &domain.Game{ID: test.gameID}, Viewers: 5}
			addChannel(tracker, domain.Channel{ID: 1, Login: "one", DisplayName: "New", Stream: listed})

			channel, _ := tracker.Channel(1)
			if channel.DisplayName != "New" || channel.Stream.Viewers != 5 {
				t.Fatalf("应按目录更新频道: %+v", channel)
			}
			if slices.Contains(channel.Stream.OfferedCampaignIDs, "campaign-1") != test.wantKept {
				t.Fatalf("目录没有说明的可推进活动处理不正确: %+v", channel.Stream)
			}
			if listed.OfferedCampaignIDs != nil {
				t.Fatalf("不应修改调用方的数据: %+v", listed)
			}
		})
	}
}

func TestOnlyFilteredDirectoryConfirmsDrops(t *testing.T) {
	t.Parallel()

	list := func(tracker *Tracker, broadcastID int64, dropsEnabled bool, startedAt time.Time) {
		tracker.AddChannel(domain.Channel{ID: 1, Login: "live", Stream: &domain.Stream{BroadcastID: broadcastID, DropsEnabled: dropsEnabled}}, startedAt)
	}
	for name, test := range map[string]struct {
		listings func(*Tracker)
		want     bool
	}{
		"没有被列出过":       {listings: func(*Tracker) {}},
		"只有不过滤的目录列出":   {listings: func(tracker *Tracker) { list(tracker, 10, false, time.Now()) }},
		"过滤的目录列出":      {listings: func(tracker *Tracker) { list(tracker, 10, true, time.Now()) }, want: true},
		"上一场直播时被列出":    {listings: func(tracker *Tracker) { list(tracker, 9, true, time.Now()) }, want: true},
		"列出它的目录查询已经过时": {listings: func(tracker *Tracker) { list(tracker, 10, true, time.Now().Add(-time.Second)) }, want: true},
		"两种目录都列出": {listings: func(tracker *Tracker) {
			list(tracker, 10, true, time.Now())
			list(tracker, 10, false, time.Now())
		}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tracker, _ := newLiveChannelTracker(t)
				test.listings(tracker)
				syncLiveChannel(t, tracker)
				if channel, _ := tracker.Channel(1); channel.Stream.DropsEnabled != test.want {
					t.Fatalf("掉宝开关不匹配: got=%t want=%t", channel.Stream.DropsEnabled, test.want)
				}
			})
		})
	}
}

func TestSetACLChannelsReplacesRestrictedChannels(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, testTrackerOptions{})
	listed := domain.Channel{ID: 1, Login: "one", Stream: &domain.Stream{BroadcastID: 10}}
	addChannel(tracker, listed)
	assertChannels := func(want ...domain.Channel) {
		t.Helper()
		if channels := tracker.Channels(); !reflect.DeepEqual(channels, want) {
			t.Fatalf("频道不匹配: got=%+v want=%+v", channels, want)
		}
	}

	tracker.SetACLChannels([]domain.Channel{{ID: 2, Login: "two", DisplayName: "Two"}, {ID: 1, Login: "one"}})
	addChannel(tracker, listed)
	restricted := listed
	restricted.ACLBased = true
	assertChannels(restricted, domain.Channel{ID: 2, Login: "two", DisplayName: "Two", ACLBased: true})

	tracker.SetACLChannels([]domain.Channel{{ID: 2, Login: "renamed"}})
	assertChannels(listed, domain.Channel{ID: 2, Login: "renamed", DisplayName: "Two", ACLBased: true})
}

func TestChannelsAreSortedByID(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, testTrackerOptions{})
	for id := range int64(20) {
		addChannel(tracker, domain.Channel{ID: 20 - id, Login: "channel"})
	}
	if channels := tracker.Channels(); len(channels) != 20 || !slices.IsSortedFunc(channels, func(a, b domain.Channel) int { return cmp.Compare(a.ID, b.ID) }) {
		t.Fatalf("频道应按 ID 排序: %+v", channels)
	}
}
