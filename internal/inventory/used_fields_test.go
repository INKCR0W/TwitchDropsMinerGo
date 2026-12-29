package inventory

import (
	"slices"
	"testing"
	"time"

	"twitchdropsminergo/internal/gql/gqltest"
)

// partialErrorMessages 是几种会带回部分数据的错误，处理方式应相同
var partialErrorMessages = []string{"service error", "server error", "failed integrity check"}

func failureAt(message, path string) responseFailure {
	return responseFailure{message: message, path: gqltest.ErrorAt(message, path).Path}
}

func rewardCampaign(id string) map[string]any {
	campaign := builderCapeRewardCampaignMap()
	endsAt := formatTime(testNow().Add(24 * time.Hour))
	campaign["id"], campaign["startsAt"], campaign["endsAt"] = id, formatTime(testNow().Add(-time.Hour)), endsAt
	reward := campaign["rewards"].([]any)[0].(map[string]any)
	reward["id"], reward["earnableUntil"] = id+"-reward", endsAt
	return campaign
}

// newStartedTwitch 有两个普通活动和两个奖励活动，其中 campaign-1 已推进 12 分钟
func newStartedTwitch(t *testing.T) (*fakeTwitch, *testRefresher) {
	t.Helper()
	twitch, refresher := newFakeTwitch(t, "campaign-1", "campaign-2")
	twitch.update(func(f *fakeTwitch) {
		f.inProgress = []any{startedCampaign("campaign-1", 12)}
		f.rewards = []any{rewardCampaign("one"), rewardCampaign("two")}
	})
	return twitch, refresher
}

func (f *fakeTwitch) fail(key string, failure responseFailure) {
	f.update(func(f *fakeTwitch) { f.failures = map[string][]responseFailure{key: {failure}} })
}

func assertCampaigns(t *testing.T, snapshot Snapshot, want ...string) {
	t.Helper()
	got := campaignIDs(snapshot.Inventory)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("活动不匹配: got=%v want=%v", got, want)
	}
}

func TestErrorsInUnusedFieldsDoNotAffectRefresh(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ key, path string }{
		"库存的游戏封面":   {"inventory", "currentUser.inventory.dropCampaignsInProgress.0.game.boxArtURL"},
		"库存的奖励图片":   {"inventory", "currentUser.inventory.dropCampaignsInProgress.0.timeBasedDrops.0.benefitEdges.0.benefit.imageAssetURL"},
		"已领奖励的图片":   {"inventory", "currentUser.inventory.gameEventDrops.0.imageURL"},
		"活动列表的主办方":  {"campaigns", "currentUser.dropCampaigns.1.owner"},
		"活动列表的游戏封面": {"campaigns", "currentUser.dropCampaigns.1.game.boxArtURL"},
		"详情的主办方":    {"campaign-2", "user.dropCampaign.owner"},
		"详情的奖励图片":   {"campaign-2", "user.dropCampaign.timeBasedDrops.0.benefitEdges.0.benefit.imageAssetURL"},
		"奖励活动的简介":   {"rewards", "rewardCampaignsAvailableToUser.0.summary"},
		"奖励活动的奖励图片": {"rewards", "rewardCampaignsAvailableToUser.0.rewards.0.bannerImage"},
	} {
		for _, message := range partialErrorMessages {
			t.Run(name+"/"+message, func(t *testing.T) {
				t.Parallel()
				twitch, refresher := newStartedTwitch(t)
				twitch.fail(test.key, failureAt(message, test.path))

				snapshot := mustRefresh(t, refresher)
				assertCampaigns(t, snapshot, "campaign-1", "campaign-2", "reward:one", "reward:two")
				if minutes := snapshot.Drops["campaign-1-first"].RealCurrentMinutes; minutes != 12 {
					t.Fatalf("进度应来自库存: %d", minutes)
				}
			})
		}
	}
}

func TestMissingDetailFieldAffectsOnlyItsCampaign(t *testing.T) {
	t.Parallel()
	const drop = "timeBasedDrops.1."
	for _, field := range []string{
		"game.slug", "allow.isEnabled", "allow.channels.0.id", "allow.channels.0.name",
		drop + "id", drop + "startAt", drop + "endAt", drop + "requiredMinutesWatched", drop + "preconditionDrops.0.id",
		drop + "benefitEdges.0.benefit", drop + "benefitEdges.0.benefit.distributionType",
	} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newFakeTwitch(t, "broken", "normal")
			failure := failureAt("failed integrity check", "user.dropCampaign."+field)
			twitch.fail("broken", failure)
			assertCompleteCampaigns(t, mustRefresh(t, refresher), "normal")

			twitch.update(func(f *fakeTwitch) { f.failures = nil })
			mustRefresh(t, refresher)
			twitch.fail("broken", failure)
			assertCompleteCampaigns(t, mustRefresh(t, refresher), "broken", "normal")
		})
	}
}

func TestMissingRewardFieldAffectsOnlyItsCampaign(t *testing.T) {
	t.Parallel()
	const campaign = "rewardCampaignsAvailableToUser.0"
	for _, path := range []string{
		campaign, campaign + ".id", campaign + ".name", campaign + ".game", campaign + ".game.id", campaign + ".game.displayName", campaign + ".game.slug",
		campaign + ".startsAt", campaign + ".endsAt", campaign + ".unlockRequirements", campaign + ".unlockRequirements.minuteWatchedGoal",
		campaign + ".rewards", campaign + ".rewards.0", campaign + ".rewards.0.id", campaign + ".rewards.0.earnableUntil",
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newStartedTwitch(t)
			failure := failureAt("server error", path)
			twitch.fail("rewards", failure)
			assertCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2", "reward:two")

			twitch.update(func(f *fakeTwitch) { f.failures = nil })
			mustRefresh(t, refresher)
			twitch.fail("rewards", failure)
			for range 2 {
				snapshot := mustRefresh(t, refresher)
				assertCampaigns(t, snapshot, "campaign-1", "campaign-2", "reward:one", "reward:two")
				if drop := snapshot.Drops["reward:one-reward"]; drop == nil || drop.RequiredMinutes != 5 {
					t.Fatalf("没查全的奖励活动应沿用上次的数据: %+v", drop)
				}
			}
		})
	}
}
