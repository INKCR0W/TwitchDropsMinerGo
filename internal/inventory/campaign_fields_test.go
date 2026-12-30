package inventory

import (
	"bytes"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"twitchdropsminergo/internal/domain"
)

func missingFromList(field string) responseFailure {
	return missingField([]any{"currentUser", "dropCampaigns", 0}, field)
}

func missingFromDetail(field string) responseFailure {
	return missingField([]any{"user", "dropCampaign"}, field)
}

func missingField(path []any, field string) responseFailure {
	for step := range strings.SplitSeq(field, ".") {
		path = append(path, step)
	}
	return responseFailure{message: "service error", path: path}
}

// listedFields 返回列表条目中除 id 和只用于显示的链接以外的字段，外加两个内部字段
func listedFields() []string {
	fields := slices.Sorted(maps.Keys(listedCampaign("any")))
	fields = slices.DeleteFunc(fields, func(field string) bool { return field == "id" || field == "accountLinkURL" })
	return append(fields, "self.isAccountConnected", "game.displayName")
}

// healthyCampaign 是没有任何错误时得到的活动
func healthyCampaign(t *testing.T, id string) *domain.DropsCampaign {
	t.Helper()
	_, refresher := newFakeTwitch(t, id)
	return mustRefresh(t, refresher).Campaigns[id]
}

func TestRefreshFillsMissingListFieldFromDetail(t *testing.T) {
	t.Parallel()
	for _, field := range listedFields() {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newFakeTwitch(t, "broken", "normal")
			twitch.update(func(f *fakeTwitch) {
				f.failures = map[string][]responseFailure{"campaigns": {missingFromList(field)}}
			})

			if got := mustRefresh(t, refresher).Campaigns["broken"]; !reflect.DeepEqual(got, healthyCampaign(t, "broken")) {
				t.Fatalf("详情应补上列表里没查到的 %s: %+v", field, got)
			}
		})
	}
}

func TestRefreshNeverUsesCampaignWithMissingField(t *testing.T) {
	t.Parallel()
	for _, field := range listedFields() {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newFakeTwitch(t, "broken", "normal")
			setFailures := func(failures map[string][]responseFailure) {
				twitch.update(func(f *fakeTwitch) { f.failures = failures })
			}
			want := healthyCampaign(t, "broken")

			setFailures(map[string][]responseFailure{"campaigns": {missingFromList(field)}, "broken": {missingFromDetail(field)}})
			if got := mustRefresh(t, refresher).Campaigns["broken"]; got != nil && !reflect.DeepEqual(got, want) {
				t.Fatalf("没有查到 %s 时不应得到残缺的活动: %+v", field, got)
			}

			setFailures(nil)
			mustRefresh(t, refresher)

			// 这次只有详情没查到，存下的数据仍是完整的
			setFailures(map[string][]responseFailure{"broken": {missingFromDetail(field)}})
			mustRefresh(t, refresher)

			setFailures(map[string][]responseFailure{"campaigns": {missingFromList(field)}, "broken": {missingFromDetail(field)}})
			for range 2 {
				if got := mustRefresh(t, refresher).Campaigns["broken"]; !reflect.DeepEqual(got, want) {
					t.Fatalf("应用上次的完整数据补上 %s: %+v", field, got)
				}
			}
		})
	}
}

func TestRefreshSkipsCampaignWithUnknownLinkState(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "broken", "normal")
	var logs bytes.Buffer
	refresher.logger = slog.New(slog.NewTextHandler(&logs, nil))
	twitch.update(func(f *fakeTwitch) {
		f.failures = map[string][]responseFailure{"campaigns": {missingFromList("self")}, "broken": {missingFromDetail("self")}}
	})

	assertCompleteCampaigns(t, mustRefresh(t, refresher), "normal")
	if !strings.Contains(logs.String(), "inventory.campaigns_incomplete") || !strings.Contains(logs.String(), "campaigns=[broken]") {
		t.Fatalf("跳过活动时应告警并带上活动名: %s", logs.String())
	}
}

func TestRefreshTreatsNullInDetailAsMissing(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "broken", "normal")
	twitch.update(func(f *fakeTwitch) {
		f.failures = map[string][]responseFailure{
			"campaigns": {missingFromList("self")},
			"broken":    {{null: []any{"user", "dropCampaign", "self"}}},
		}
	})

	assertCompleteCampaigns(t, mustRefresh(t, refresher), "normal")
}

func TestRefreshUsesDetailStatusWhenListStatusIsMissing(t *testing.T) {
	t.Parallel()
	for status, want := range map[string][]string{
		"ACTIVE":   {"broken", "normal"},
		"EXPIRED":  {"normal"},
		"DISABLED": {"normal"},
	} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			twitch, refresher := newFakeTwitch(t, "broken", "normal")
			twitch.update(func(f *fakeTwitch) {
				f.detailStatus = status
				f.failures = map[string][]responseFailure{"campaigns": {missingFromList("status")}}
			})

			assertCompleteCampaigns(t, mustRefresh(t, refresher), want...)
		})
	}
}

func TestRefreshFailsWhenEveryListEntryIsMissing(t *testing.T) {
	t.Parallel()
	twitch, refresher := newFakeTwitch(t, "campaign-1", "campaign-2")
	assertCompleteCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2")

	twitch.update(func(f *fakeTwitch) {
		f.failures = map[string][]responseFailure{"campaigns": {
			{message: "service error", path: []any{"currentUser", "dropCampaigns", 0}},
			{message: "service error", path: []any{"currentUser", "dropCampaigns", 1}},
		}}
	})
	snapshot, err := refresher.Refresh(t.Context(), RefreshOptions{})
	if err == nil || !strings.Contains(err.Error(), "service error (currentUser.dropCampaigns.0)") {
		t.Fatalf("条目一个都没查到应刷新失败并说明原因: 活动 %d 个，错误 %v", len(snapshot.Inventory), err)
	}

	twitch.update(func(f *fakeTwitch) {
		f.failures = map[string][]responseFailure{"campaign-1": {{message: "service error", path: []any{"user", "dropCampaign"}}}}
	})
	assertCompleteCampaigns(t, mustRefresh(t, refresher), "campaign-1", "campaign-2")
}
