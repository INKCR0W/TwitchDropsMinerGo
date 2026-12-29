package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/gql/gqltest"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/inventory"
)

// partialErrorMessages 是几种会带回部分数据的错误，处理方式应相同
var partialErrorMessages = []string{"service error", "server error", "failed integrity check"}

const (
	partialCampaign = `{"id":"rust","name":"rust","status":"ACTIVE","startAt":"2020-01-01T00:00:00Z","endAt":"2099-01-01T00:00:00Z",
		"game":{"id":"1","displayName":"Rust","slug":"rust","boxArtURL":"x"},"self":{"isAccountConnected":true},"accountLinkURL":"x","owner":{"id":"1"},
		"allow":{"isEnabled":true,"channels":null},"timeBasedDrops":[{"id":"drop","name":"drop","startAt":"2020-01-01T00:00:00Z","endAt":"2099-01-01T00:00:00Z",
		"requiredMinutesWatched":60,"preconditionDrops":null,"self":{"isClaimed":false,"dropInstanceID":null,"currentMinutesWatched":12},
		"benefitEdges":[{"benefit":{"id":"benefit","name":"benefit","distributionType":"DIRECT_ENTITLEMENT","imageAssetURL":"x"}}]}]}`
	// 没有关联账号，不能挂
	partialUnlinked = `{"id":"unlinked","name":"unlinked","status":"ACTIVE","startAt":"2020-01-01T00:00:00Z","endAt":"2099-01-01T00:00:00Z",
		"game":{"id":"1","displayName":"Rust","slug":"rust"},"self":{"isAccountConnected":false},"allow":{"isEnabled":true,"channels":null},
		"timeBasedDrops":[{"id":"unlinked-drop","name":"drop","startAt":"2020-01-01T00:00:00Z","endAt":"2099-01-01T00:00:00Z","requiredMinutesWatched":60,
		"self":{"isClaimed":false,"dropInstanceID":null,"currentMinutesWatched":3},"benefitEdges":[]}]}`
	partialEdge = `{"node":{"id":"ID0","viewersCount":5,"title":"t","previewImageURL":"p","game":{"id":"1","displayName":"Rust"},"broadcaster":{"id":"ID","login":"ID","displayName":"ID"}}}`
)

// partialReplies 是各操作的正常响应，频道 1 和 2 在播 Rust
var partialReplies = map[string]string{
	"Inventory":                            `{"currentUser":{"inventory":{"dropCampaignsInProgress":[` + partialCampaign + `,` + partialUnlinked + `],"gameEventDrops":[{"id":"other","lastAwardedAt":"2020-01-01T00:00:00Z","imageURL":"x"}]}}}`,
	"ViewerDropsDashboard":                 `{"currentUser":{"dropCampaigns":[` + partialCampaign + `]},"rewardCampaignsAvailableToUser":[]}`,
	"DropCampaignDetails":                  `{"user":{"dropCampaign":` + partialCampaign + `}}`,
	"DirectoryPage_Game":                   `{"game":{"streams":{"edges":[` + strings.ReplaceAll(partialEdge, "ID", "1") + `,` + strings.ReplaceAll(partialEdge, "ID", "2") + `]}}}`,
	"VideoPlayerStreamInfoOverlayChannel":  `{"user":{"displayName":"n","profileURL":"p","stream":{"id":"10"},"broadcastSettings":{"title":"t","game":{"id":"1","displayName":"Rust"}}}}`,
	"DropsHighlightService_AvailableDrops": `{"channel":{"viewerDropCampaigns":[{"id":"rust","game":{"id":"1"}}]}}`,
	"DropCurrentSessionContext":            `{"currentUser":{"dropCurrentSession":{"dropID":"drop","currentMinutesWatched":13,"channel":{"id":"1"}}}}`,
	"PlaybackAccessToken":                  `{"streamPlaybackAccessToken":{"value":"v","signature":"s","authorization":{"isForbidden":false}}}`,
}

// newPartialErrorClient 返回查询 operation 时 paths 处都出错的客户端
func newPartialErrorClient(t *testing.T, operation, message string, paths ...string) *gql.Client {
	t.Helper()
	return gqltest.NewClient(t, func(request gql.Operation) gql.Response {
		response := gql.Response{Data: json.RawMessage(partialReplies[request.OperationName])}
		if request.OperationName == operation {
			for _, path := range paths {
				response.Errors = append(response.Errors, gqltest.ErrorAt(message, path))
			}
		}
		return response
	})
}

func TestCurrentDropDependsOnlyOnUsedFields(t *testing.T) {
	t.Parallel()
	const session = "currentUser.dropCurrentSession"
	for path, known := range map[string]bool{
		session + ".channel":               true,
		"currentUser":                      false,
		session:                            false,
		session + ".dropID":                false,
		session + ".currentMinutesWatched": false,
	} {
		for _, message := range partialErrorMessages {
			t.Run(path+"/"+message, func(t *testing.T) {
				t.Parallel()
				scheduler := newTestScheduler(t, testSchedulerOptions{gqlClient: newPartialErrorClient(t, "DropCurrentSessionContext", message, path)})
				dropID, minutes, err := scheduler.fetchCurrentDrop(t.Context(), 1)
				if known && (dropID != "drop" || minutes != 13 || err != nil) || !known && err == nil {
					t.Fatalf("查询结果不匹配: known=%t drop=%q minutes=%d err=%v", known, dropID, minutes, err)
				}
			})
		}
	}
}

func TestClaimDependsOnlyOnUsedFields(t *testing.T) {
	t.Parallel()
	const eligible, alreadyClaimed = "ELIGIBLE_FOR_ALL", "DROP_INSTANCE_ALREADY_CLAIMED"
	for _, test := range []struct {
		status, path string
		granted      bool
	}{
		{eligible, "claimDropRewards.isUserAccountConnected", true},
		{eligible, "claimDropRewards.dropType.campaign", true},
		{eligible, "claimDropRewards", false},
		{eligible, "claimDropRewards.status", false},
		{eligible, "claimDropRewards.dropType", false},
		{eligible, "claimDropRewards.dropType.id", false},
		{alreadyClaimed, "claimDropRewards.dropType", true},
		{alreadyClaimed, "claimDropRewards.dropType.id", true},
		{alreadyClaimed, "claimDropRewards.status", false},
	} {
		for _, message := range partialErrorMessages {
			granted := test.granted
			t.Run(test.status+"/"+test.path+"/"+message, func(t *testing.T) {
				t.Parallel()
				scheduler := newTestScheduler(t, testSchedulerOptions{gqlClient: gqltest.NewClient(t, func(gql.Operation) gql.Response {
					return gql.Response{
						Data: map[string]any{"claimDropRewards": map[string]any{
							"status": test.status, "isUserAccountConnected": true,
							"dropType": map[string]any{"id": "drop", "campaign": map[string]any{"id": "rust"}},
						}},
						Errors: []gql.ResponseError{gqltest.ErrorAt(message, test.path)},
					}
				})})
				now := testTime()
				spec := campaignSpecWithDrop("campaign-claim", rust, now.Add(-time.Hour), now.Add(time.Hour), nil, domain.TimedDropSpec{ClaimID: claimTestInstance})
				scheduler.snapshot = snapshotFromCampaigns(mustCampaign(t, spec))

				claimed, err := scheduler.claimDrop(t.Context(), scheduler.snapshotCopy().Drops[claimTestDropID])
				if recorded := scheduler.snapshotCopy().Drops[claimTestDropID].IsClaimed; claimed != granted || recorded != granted || (err == nil) != granted {
					t.Fatalf("领取结果不匹配: want=%t claimed=%t recorded=%t err=%v", granted, claimed, recorded, err)
				}
			})
		}
	}
}

// 原来跟踪频道 1 和 3，目录里现在是 1 和 2，查全时才能移除 3
func TestDirectoryErrorsNeverRemoveLiveChannels(t *testing.T) {
	t.Parallel()
	const first, second = "game.streams.edges.0", "game.streams.edges.1"
	for name, test := range map[string]struct {
		paths     []string
		want      []int64
		wantRetry bool
	}{
		"没有错误":   {want: []int64{1, 2}},
		"预览图":    {paths: []string{first + ".node.previewImageURL"}, want: []int64{1, 2}},
		"条目":     {paths: []string{first}, want: []int64{1, 2, 3}},
		"条目的直播":  {paths: []string{first + ".node"}, want: []int64{1, 2, 3}},
		"条目的主播":  {paths: []string{first + ".node.broadcaster"}, want: []int64{1, 2, 3}},
		"条目的登录名": {paths: []string{first + ".node.broadcaster.login"}, want: []int64{1, 2, 3}},
		"条目的场次":  {paths: []string{first + ".node.id"}, want: []int64{1, 2, 3}},
		"条目的游戏":  {paths: []string{first + ".node.game"}, want: []int64{1, 2, 3}},
		"全部条目":   {paths: []string{first + ".node", second + ".node"}, want: []int64{1, 3}, wantRetry: true},
		"整个列表":   {paths: []string{"game.streams.edges"}, want: []int64{1, 3}, wantRetry: true},
		"游戏":     {paths: []string{"game"}, want: []int64{1, 3}, wantRetry: true},
	} {
		for _, message := range partialErrorMessages {
			t.Run(name+"/"+message, func(t *testing.T) {
				t.Parallel()
				client := newPartialErrorClient(t, "DirectoryPage_Game", message, test.paths...)
				scheduler := newTestScheduler(t, testSchedulerOptions{gqlClient: client, tracker: newWatchTracker(t, client, livePlayback{}), now: time.Now})
				scheduler.snapshot = snapshotFromCampaigns(mustCampaign(t, campaignsFor(rust)(time.Now())[0]))
				scheduler.wantedGames = []domain.Game{rust}
				for _, id := range []int64{1, 3} {
					trackChannels(scheduler, domain.Channel{ID: id, Login: "live", Stream: &domain.Stream{BroadcastID: 1, Game: &rust, DropsEnabled: true}})
				}

				_, err := scheduler.handleChannelsFetch(t.Context())
				if (err != nil) != test.wantRetry {
					t.Fatalf("是否重试不匹配: want=%t err=%v", test.wantRetry, err)
				}
				var got []int64
				for _, channel := range scheduler.tracker.Channels() {
					if channel.Online() {
						got = append(got, channel.ID)
					}
				}
				if !slices.Equal(got, test.want) {
					t.Fatalf("留下的频道不匹配: got=%v want=%v", got, test.want)
				}
			})
		}
	}
}

// livePlayback 是一直在播的播放接口，每次心跳通知一次
type livePlayback struct{ heartbeats chan struct{} }

func (p livePlayback) Do(ctx context.Context, request httpclient.Request) (httpclient.Response, error) {
	if request.Method == http.MethodHead {
		select {
		case p.heartbeats <- struct{}{}:
		case <-ctx.Done():
		}
	}
	return httpclient.Response{StatusCode: http.StatusOK, Body: []byte("#EXTM3U\nhttps://video.example/live.ts")}, nil
}

func TestMinerStartsWatchingDespiteRecoverableErrors(t *testing.T) {
	t.Parallel()
	const started = "currentUser.inventory.dropCampaignsInProgress.0."
	for _, test := range []struct{ operation, path string }{
		{"Inventory", started + "game.boxArtURL"},
		{"Inventory", started + "game"},
		{"Inventory", started + "self"},
		{"Inventory", started + "allow"},
		{"Inventory", started + "accountLinkURL"},
		{"Inventory", "currentUser.inventory.dropCampaignsInProgress.1"},
		{"Inventory", "currentUser.inventory.dropCampaignsInProgress.1.timeBasedDrops.0.self"},
		{"Inventory", "currentUser.inventory.gameEventDrops"},
		{"ViewerDropsDashboard", "currentUser.dropCampaigns.0.owner"},
		{"DropCampaignDetails", "user.dropCampaign.timeBasedDrops.0.benefitEdges.0.benefit.imageAssetURL"},
		{"DirectoryPage_Game", "game.streams.edges.0.node.previewImageURL"},
		{"VideoPlayerStreamInfoOverlayChannel", "user.profileURL"},
		{"DropsHighlightService_AvailableDrops", "channel.viewerDropCampaigns.0.game"},
		{"PlaybackAccessToken", "streamPlaybackAccessToken.authorization"},
	} {
		t.Run(test.operation+"/"+test.path, func(t *testing.T) {
			t.Parallel()
			client := newPartialErrorClient(t, test.operation, "server error", test.path)
			refresher, err := inventory.NewRefresher(inventory.Options{GQLClient: client, AuthState: &fakeAuthState{snapshot: auth.Snapshot{UserID: 1}}})
			if err != nil {
				t.Fatalf("NewRefresher 返回错误: %v", err)
			}
			playback := livePlayback{heartbeats: make(chan struct{})}
			scheduler := newTestScheduler(t, testSchedulerOptions{
				gqlClient: client, refresher: refresher, tracker: newWatchTracker(t, client, playback), now: time.Now,
			})

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- scheduler.Run(ctx) }()
			select {
			case <-playback.heartbeats:
				cancel()
				if err := <-stopped; err != nil {
					t.Fatalf("Run 返回错误: %v", err)
				}
			case err := <-stopped:
				t.Fatalf("应开始观看，实际没有心跳就结束: %v", err)
			}
		})
	}
}
