package inventory

import (
	"bytes"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"

	"twitchdropsminergo/internal/domain"
)

const startedPath = "currentUser.inventory.dropCampaignsInProgress.0."

// 库存中活动自身的字段，详情都有，活动列表没有频道限制，游戏要带 slug 才算完整
var (
	startedListedFields = []string{"name", "self", "self.isAccountConnected", "startAt", "endAt", "status"}
	startedGameFields   = []string{"game", "game.id", "game.name", "game.displayName", "game.slug"}
	startedAllowFields  = []string{
		"allow", "allow.isEnabled", "allow.channels", "allow.channels.0", "allow.channels.0.id", "allow.channels.0.name",
	}
	startedFields = slices.Concat(startedListedFields, startedGameFields, startedAllowFields)
)

func forEachStartedField(t *testing.T, fields []string, test func(t *testing.T, field string)) {
	for _, field := range fields {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			test(t, field)
		})
	}
}

// startedWithoutErrors 是没有任何错误时得到的 campaign-1
func startedWithoutErrors(t *testing.T) *domain.DropsCampaign {
	t.Helper()
	_, refresher := newStartedTwitch(t)
	return mustRefresh(t, refresher).Campaigns["campaign-1"]
}

func TestMissingStartedFieldIsFilledFromListAndDetail(t *testing.T) {
	t.Parallel()
	forEachStartedField(t, startedFields, func(t *testing.T, field string) {
		want := startedWithoutErrors(t)
		twitch, refresher := newStartedTwitch(t)
		failure := failureAt("server error", startedPath+field)
		twitch.fail("inventory", failure)
		if got := mustRefresh(t, refresher).Campaigns["campaign-1"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("首次刷新应由列表和详情补上: %+v", got)
		}

		twitch.update(func(f *fakeTwitch) {
			f.failures["campaign-1"] = []responseFailure{failureAt("server error", "user.dropCampaign")}
		})
		if got := mustRefresh(t, refresher).Campaigns["campaign-1"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("详情没查到时应由上次的数据补上: %+v", got)
		}
	})
}

func TestStartedCampaignIsSkippedWhenFieldCannotBeFilled(t *testing.T) {
	t.Parallel()
	forEachStartedField(t, startedFields, func(t *testing.T, field string) {
		twitch, refresher := newStartedTwitch(t)
		var logs bytes.Buffer
		refresher.logger = slog.New(slog.NewTextHandler(&logs, nil))
		twitch.update(func(f *fakeTwitch) {
			f.listed = nil
			f.failures = map[string][]responseFailure{
				"inventory":  {failureAt("server error", startedPath+field)},
				"campaign-1": {failureAt("server error", "user.dropCampaign")},
			}
		})

		assertCampaigns(t, mustRefresh(t, refresher), "reward:one", "reward:two")
		if !strings.Contains(logs.String(), "inventory.campaigns_incomplete") || !strings.Contains(logs.String(), "campaigns=[campaign-1]") {
			t.Fatalf("跳过活动时应告警: %s", logs.String())
		}
	})
}

func TestStartedCampaignIsKeptWithoutAccountLink(t *testing.T) {
	t.Parallel()
	twitch, refresher := newStartedTwitch(t)
	twitch.fail("inventory", failureAt("server error", startedPath+"accountLinkURL"))
	twitch.update(func(f *fakeTwitch) { f.listed = []string{"campaign-2"} })

	assertCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2", "reward:one", "reward:two")
}

// 首次刷新就没查到详情时，只有列表能补，补不全的活动要整个跳过，否则领过的掉宝会变成没领
func TestStartedCampaignWithoutDetailDependsOnList(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		listHasSlug     bool
		filled, skipped []string
	}{
		"列表带 slug":  {true, slices.Concat(startedListedFields, startedGameFields), startedAllowFields},
		"列表不带 slug": {false, startedListedFields, slices.Concat(startedGameFields, startedAllowFields)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := startedWithoutErrors(t)
			refresh := func(t *testing.T, field string) Snapshot {
				twitch, refresher := newStartedTwitch(t)
				twitch.update(func(f *fakeTwitch) {
					f.listHasSlug = test.listHasSlug
					f.failures = map[string][]responseFailure{
						"inventory":  {failureAt("server error", startedPath+field)},
						"campaign-1": {failureAt("server error", "user.dropCampaign")},
					}
				})
				return mustRefresh(t, refresher)
			}

			forEachStartedField(t, test.filled, func(t *testing.T, field string) {
				if got := refresh(t, field).Campaigns["campaign-1"]; !reflect.DeepEqual(got, want) {
					t.Fatalf("应由列表补上: %+v", got)
				}
			})
			forEachStartedField(t, test.skipped, func(t *testing.T, field string) {
				assertCampaigns(t, refresh(t, field), "campaign-2", "reward:one", "reward:two")
			})
		})
	}
}

func TestStartedCampaignUsesNullRestrictionFromDetail(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"allow", "allow.isEnabled", "allow.channels", "allow.channels.0", "allow.channels.0.id"} {
		for _, null := range []string{"allow", "allow.channels"} {
			t.Run(field+"/"+null, func(t *testing.T) {
				t.Parallel()
				twitch, refresher := newStartedTwitch(t)
				twitch.update(func(f *fakeTwitch) {
					f.failures = map[string][]responseFailure{
						"inventory":  {failureAt("server error", startedPath+field)},
						"campaign-1": {{null: failureAt("", "user.dropCampaign."+null).path}},
					}
				})

				campaign := mustRefresh(t, refresher).Campaigns["campaign-1"]
				if campaign == nil || len(campaign.AllowedChannels) != 0 {
					t.Fatalf("详情没有频道限制时活动应保留且不限定频道: %+v", campaign)
				}
			})
		}
	}
}
