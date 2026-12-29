package inventory

import (
	"bytes"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"twitchdropsminergo/internal/rewards"
)

// newInventoryTwitch 的库存有 campaign-1 和 campaign-3，campaign-2 只在列表里，campaign-1 在列表中的情况由 listing 决定
func newInventoryTwitch(t *testing.T, listing string) (*fakeTwitch, *testRefresher) {
	t.Helper()
	twitch, refresher := newStartedTwitch(t)
	twitch.update(func(f *fakeTwitch) {
		f.inProgress = append(f.inProgress, startedCampaign("campaign-3", 5))
		f.listed = []string{"campaign-1", "campaign-2", "campaign-3"}
		switch listing {
		case "已结束":
			f.ended = "campaign-1"
			endCampaign(f.inProgress[0].(map[string]any))
		case "不在列表里":
			f.listed = f.listed[1:]
		}
	})
	return twitch, refresher
}

func TestInventoryErrorAffectsOnlyUnknownCampaigns(t *testing.T) {
	t.Parallel()
	const entry, awarded = "currentUser.inventory.dropCampaignsInProgress.0", "currentUser.inventory.gameEventDrops"
	const started, drop = entry + ".timeBasedDrops.0.", entry + ".timeBasedDrops.1."
	all := []string{"campaign-1", "campaign-2", "campaign-3", "reward:one", "reward:two"}
	withoutBroken := []string{"campaign-2", "campaign-3", "reward:one", "reward:two"}
	onlyStarted := []string{"campaign-1", "campaign-3", "reward:one", "reward:two"}
	onlyKnownStarted := []string{"campaign-3", "reward:one", "reward:two"}

	for _, test := range []struct {
		found []string
		paths []string
	}{
		{all, []string{entry + ".name", entry + ".game", entry + ".self", entry + ".startAt", entry + ".endAt", entry + ".status", entry + ".allow"}},
		{withoutBroken, []string{
			entry + ".timeBasedDrops", entry + ".timeBasedDrops.0",
			drop + "id", drop + "startAt", drop + "endAt", drop + "requiredMinutesWatched", drop + "preconditionDrops.0.id",
			started + "self", started + "self.isClaimed", started + "self.currentMinutesWatched", started + "self.dropInstanceID",
			drop + "benefitEdges.0", drop + "benefitEdges.0.benefit.id", drop + "benefitEdges.0.benefit.distributionType",
		}},
		{onlyKnownStarted, []string{entry, entry + ".id"}},
		{onlyStarted, []string{awarded, awarded + ".0", awarded + ".0.id", awarded + ".0.lastAwardedAt"}},
	} {
		for _, path := range test.paths {
			for _, listing := range []string{"在列表里", "已结束", "不在列表里"} {
				t.Run(path+"/"+listing, func(t *testing.T) {
					t.Parallel()
					twitch, refresher := newInventoryTwitch(t, listing)
					failure := failureAt("failed integrity check", path)

					twitch.fail("inventory", failure)
					assertCampaigns(t, mustRefresh(t, refresher), test.found...)

					twitch.update(func(f *fakeTwitch) { f.failures = nil })
					want := mustRefresh(t, refresher)
					assertCampaigns(t, want, all...)

					twitch.fail("inventory", failure)
					for range 2 {
						got := mustRefresh(t, refresher)
						got.Incomplete, got.StartedUnknown = nil, false
						if !reflect.DeepEqual(got, want) {
							t.Fatalf("运行中出错不应改变已有的活动: got=%v want=%v", campaignIDs(got.Inventory), campaignIDs(want.Inventory))
						}
					}
				})
			}
		}
	}
}

// 库存里的掉宝不带领取状态时要靠已领奖励判断，已领奖励没查全就不能断定没领
func TestMissingAwardKeepsInferredClaim(t *testing.T) {
	t.Parallel()
	const awarded = "currentUser.inventory.gameEventDrops"
	for _, path := range []string{awarded, awarded + ".0", awarded + ".0.lastAwardedAt"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newStartedTwitch(t)
			twitch.update(func(f *fakeTwitch) {
				f.awarded = "benefit-campaign-1-second"
				delete(f.inProgress[0].(map[string]any)["timeBasedDrops"].([]map[string]any)[1], "self")
			})
			failure := failureAt("server error", path)

			twitch.fail("inventory", failure)
			if campaign := mustRefresh(t, refresher).Campaigns["campaign-1"]; campaign != nil {
				t.Fatalf("首次刷新时不知道是否领过，应跳过: %+v", campaign)
			}

			twitch.update(func(f *fakeTwitch) { f.failures = nil })
			mustRefresh(t, refresher)
			twitch.fail("inventory", failure)
			for range 2 {
				if drop := mustRefresh(t, refresher).Drops["campaign-1-second"]; drop == nil || !drop.IsClaimed {
					t.Fatalf("领过的掉宝不能变成没领: %+v", drop)
				}
			}
		})
	}
}

func TestUnknownInventoryDoesNotReviveRewardCampaigns(t *testing.T) {
	t.Parallel()
	twitch, refresher := newStartedTwitch(t)
	assertCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2", "reward:one", "reward:two")

	twitch.fail("inventory", failureAt("server error", "currentUser.inventory.dropCampaignsInProgress.0"))
	refresher.UpdateRewardProgress(map[string]rewards.Progress{"reward:one": {CompletedAt: testNow()}})
	assertCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2", "reward:two")

	twitch.update(func(f *fakeTwitch) { f.rewards = nil })
	assertCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2")
}

func TestLastingInventoryErrorIsWarnedOncePerRefresh(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"", ".id", ".timeBasedDrops.0.self"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newStartedTwitch(t)
			var logs bytes.Buffer
			refresher.logger = slog.New(slog.NewTextHandler(&logs, nil))
			twitch.fail("inventory", failureAt("server error", "currentUser.inventory.dropCampaignsInProgress.0"+field))
			twitch.update(func(f *fakeTwitch) { f.listed = nil })

			for refreshes := range 3 {
				mustRefresh(t, refresher)
				if got := strings.Count(logs.String(), "level=WARN"); got != refreshes+1 {
					t.Fatalf("每次刷新应告警一次: 刷新 %d 次，告警 %d 次\n%s", refreshes+1, got, logs.String())
				}
			}
		})
	}
}
