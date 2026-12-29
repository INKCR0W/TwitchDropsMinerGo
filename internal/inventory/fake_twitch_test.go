package inventory

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/gql/gqltest"
)

// responseFailure 是响应中的一个错误，null 为数据实际缺失的位置，省略时与 path 相同
type responseFailure struct {
	message string
	path    []any
	null    []any
}

// fakeTwitch 模拟 Twitch 的库存接口，failures 的键为 inventory、campaigns、rewards 或活动 ID，
// ended 是列表和详情里已经结束的活动，detailStatus 不为空时替换活动详情里的状态
type fakeTwitch struct {
	mu           sync.Mutex
	now          time.Time
	inProgress   []any
	awarded      string // 已领奖励的 ID
	listed       []string
	ended        string
	listHasSlug  bool
	detailStatus string
	rewards      []any
	failures     map[string][]responseFailure
}

// testRefresher 像调度器一样保存上次的快照，用来补上没查全的活动
type testRefresher struct {
	*Refresher
	previous Snapshot
}

func mustRefresh(t *testing.T, refresher *testRefresher) Snapshot {
	t.Helper()
	snapshot, err := refresher.Refresh(t.Context(), RefreshOptions{})
	if err != nil {
		t.Fatalf("Refresh 返回错误: %v", err)
	}
	refresher.previous = snapshot.WithPrevious(refresher.previous, refresher.now(), RefreshOptions{})
	return refresher.previous
}

func newFakeTwitch(t *testing.T, listed ...string) (*fakeTwitch, *testRefresher) {
	t.Helper()

	twitch := &fakeTwitch{now: testNow(), inProgress: []any{}, awarded: "benefit-other", listed: listed}
	refresher, err := NewRefresher(Options{
		GQLClient: gqltest.NewClient(t, func(operation gql.Operation) gql.Response { return twitch.reply(t, operation) }),
		AuthState: &fakeAuthState{snapshot: auth.Snapshot{UserID: 42}},
		Clock: func() time.Time {
			twitch.mu.Lock()
			defer twitch.mu.Unlock()
			return twitch.now
		},
	})
	if err != nil {
		t.Fatalf("NewRefresher 返回错误: %v", err)
	}
	return twitch, &testRefresher{Refresher: refresher}
}

func (f *fakeTwitch) update(change func(*fakeTwitch)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeTwitch) reply(t *testing.T, operation gql.Operation) gql.Response {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch operation.OperationName {
	case "Inventory":
		return f.respond(t, "inventory", map[string]any{"currentUser": map[string]any{"inventory": map[string]any{
			"dropCampaignsInProgress": f.inProgress,
			"gameEventDrops": []any{
				map[string]any{"id": f.awarded, "lastAwardedAt": formatTime(testNow())},
			},
		}}})
	case "ViewerDropsDashboard":
		campaigns := make([]any, 0, len(f.listed))
		for _, id := range f.listed {
			campaign := listedCampaign(id)
			if id == f.ended {
				endCampaign(campaign)
			}
			if f.listHasSlug {
				campaign["game"] = testGameMap(7, "Game", "game", "")
			}
			campaigns = append(campaigns, campaign)
		}
		dashboard := map[string]any{"currentUser": map[string]any{"dropCampaigns": campaigns}}
		if operation.Variables["fetchRewardCampaigns"] == true {
			dashboard["rewardCampaignsAvailableToUser"] = f.rewards
			return f.respond(t, "rewards", dashboard)
		}
		return f.respond(t, "campaigns", dashboard)
	case "DropCampaignDetails":
		id := operation.Variables["dropID"].(string)
		campaign := detailedCampaign(id)
		if id == f.ended {
			endCampaign(campaign)
		}
		if f.detailStatus != "" {
			campaign["status"] = f.detailStatus
		}
		return f.respond(t, id, map[string]any{"user": map[string]any{"dropCampaign": campaign}})
	default:
		t.Errorf("收到意外操作: %s", operation.OperationName)
		return gql.Response{}
	}
}

func (f *fakeTwitch) respond(t *testing.T, key string, data any) gql.Response {
	failures := f.failures[key]
	if len(failures) == 0 {
		return gql.Response{Data: data}
	}

	encoded, err := json.Marshal(data)
	if err != nil {
		t.Errorf("编码响应数据失败: %v", err)
	}
	var root any
	if err := json.Unmarshal(encoded, &root); err != nil {
		t.Errorf("解码响应数据失败: %v", err)
	}
	response := gql.Response{Data: root}
	for _, failure := range failures {
		missing := failure.null
		if missing == nil {
			missing = failure.path
		}
		response.Data = withNull(response.Data, missing)
		if failure.message != "" {
			response.Errors = append(response.Errors, gql.ResponseError{Message: failure.message, Path: failure.path})
		}
	}
	return response
}

func withNull(value any, path []any) any {
	if len(path) == 0 {
		return nil
	}
	switch step := path[0].(type) {
	case string:
		value.(map[string]any)[step] = withNull(value.(map[string]any)[step], path[1:])
	case int:
		value.([]any)[step] = withNull(value.([]any)[step], path[1:])
	}
	return value
}

// listedCampaign 是活动列表里的条目，不含限定频道、掉宝和游戏 slug
func listedCampaign(id string) map[string]any {
	campaign := detailedCampaign(id)
	delete(campaign, "allow")
	delete(campaign, "timeBasedDrops")
	delete(campaign["game"].(map[string]any), "slug")
	return campaign
}

func detailedCampaign(id string) map[string]any {
	startsAt, endsAt := testNow().Add(-time.Hour), testNow().Add(24*time.Hour)
	drop := func(dropID string, preconditions ...string) map[string]any {
		return testDropMap(testDropInput{
			id: dropID, name: dropID, startsAt: startsAt, endsAt: endsAt, required: 30, preconditions: preconditions,
			benefits: []map[string]any{testBenefitMap("benefit-"+dropID, "Reward", "DIRECT_ENTITLEMENT")},
		})
	}
	campaign := testCampaignMap(testCampaignInput{
		id: id, name: id, status: "ACTIVE", linked: true, startsAt: startsAt, endsAt: endsAt,
		game: testGameMap(7, "Game", "game", ""),
		allow: map[string]any{"isEnabled": true, "channels": []any{
			map[string]any{"id": "9001", "name": "allowed", "displayName": "Allowed"},
		}},
		drops: []map[string]any{drop(id + "-first"), drop(id+"-second", id+"-first")},
	})
	campaign["owner"] = map[string]any{"id": "1", "name": "Owner"}
	return campaign
}

func endCampaign(campaign map[string]any) {
	campaign["status"], campaign["endAt"] = "EXPIRED", formatTime(testNow().Add(-time.Minute))
}

// startedCampaign 是库存里已推进 minutes 分钟的活动
func startedCampaign(id string, minutes int) map[string]any {
	campaign := detailedCampaign(id)
	for index, drop := range campaign["timeBasedDrops"].([]map[string]any) {
		drop["self"] = map[string]any{"dropInstanceID": nil, "isClaimed": false, "currentMinutesWatched": minutes * (1 - index)}
	}
	return campaign
}
