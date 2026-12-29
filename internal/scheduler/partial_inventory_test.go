package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/gql/gqltest"
	"twitchdropsminergo/internal/inventory"
)

// 推送带来认领 ID 并领取之后，库存连续两次出错再恢复，领取结果和失败计时都不能丢
func TestClaimSurvivesPartialInventory(t *testing.T) {
	t.Parallel()
	const entry, awarded = "currentUser.inventory.dropCampaignsInProgress.0", "currentUser.inventory.gameEventDrops"
	for _, granted := range []bool{true, false} {
		for _, isListed := range []bool{true, false} {
			for _, path := range []string{
				entry, entry + ".id", entry + ".name", entry + ".self", entry + ".allow",
				entry + ".timeBasedDrops", entry + ".timeBasedDrops.0.id", entry + ".timeBasedDrops.0.self", awarded, awarded + ".0",
			} {
				t.Run(fmt.Sprintf("领取成功%t/在列表里%t/%s", granted, isListed, path), func(t *testing.T) {
					t.Parallel()
					var isFailing atomic.Bool
					client := gqltest.NewClient(t, func(request gql.Operation) gql.Response {
						response := gql.Response{Data: json.RawMessage(partialReplies[request.OperationName])}
						switch {
						case request.OperationName == "DropsPage_ClaimDropRewards" && granted:
							response.Data = json.RawMessage(`{"claimDropRewards":{"status":"ELIGIBLE_FOR_ALL"}}`)
						case request.OperationName == "DropsPage_ClaimDropRewards":
							response.Data = json.RawMessage(`{"claimDropRewards":{"status":"REJECTED"}}`)
						case request.OperationName == "ViewerDropsDashboard" && !isListed:
							response.Data = json.RawMessage(`{"currentUser":{"dropCampaigns":[]},"rewardCampaignsAvailableToUser":[]}`)
						case request.OperationName == "Inventory" && isFailing.Load():
							response.Errors = []gql.ResponseError{gqltest.ErrorAt("server error", path)}
						}
						return response
					})
					refresher, err := inventory.NewRefresher(inventory.Options{GQLClient: client, AuthState: &fakeAuthState{snapshot: auth.Snapshot{UserID: 1}}})
					if err != nil {
						t.Fatalf("NewRefresher 返回错误: %v", err)
					}
					claimedAt := testTime()
					var elapsed atomic.Int64
					scheduler := newTestScheduler(t, testSchedulerOptions{gqlClient: client, refresher: refresher, now: func() time.Time {
						return claimedAt.Add(time.Duration(elapsed.Load()))
					}})
					t.Cleanup(scheduler.cancelMaintenance)
					refresh := func() {
						t.Helper()
						if _, err := scheduler.handleInventoryFetch(t.Context()); err != nil {
							t.Fatalf("handleInventoryFetch 返回错误: %v", err)
						}
					}

					refresh()
					drop, err := scheduler.updateDropClaim("drop", "claim")
					if err != nil || drop == nil {
						t.Fatalf("updateDropClaim 返回 %+v err=%v", drop, err)
					}
					if claimed, _ := scheduler.claimDrop(t.Context(), drop); claimed != granted {
						t.Fatalf("前置条件: 领取结果不匹配: got=%t want=%t", claimed, granted)
					}

					elapsed.Store(int64(2 * time.Hour))
					for _, failing := range []bool{true, true, false} {
						isFailing.Store(failing)
						refresh()
						drop := scheduler.snapshotCopy().Drops["drop"]
						if drop == nil || drop.ClaimID != "claim" || drop.IsClaimed != granted {
							t.Fatalf("领取结果丢失: 库存出错=%t %+v", failing, drop)
						}
						scheduler.mu.RLock()
						failure := scheduler.earliestClaimFailureLocked(scheduler.nowUTC())
						scheduler.mu.RUnlock()
						if failure.Since.IsZero() != granted || (!granted && !failure.Since.Equal(claimedAt)) {
							t.Fatalf("领取失败应从第一次算起: 库存出错=%t %+v", failing, failure)
						}
					}
				})
			}
		}
	}
}

func TestIncompleteRefreshIsRetriedOnce(t *testing.T) {
	t.Parallel()
	incomplete := inventory.Snapshot{Incomplete: []string{"campaign"}}
	const reload = DefaultMaintenanceReload
	for name, test := range map[string]struct {
		snapshots []inventory.Snapshot // 各次刷新的结果，用完后重复最后一个
		want      []time.Duration
	}{
		"没有出错":   {[]inventory.Snapshot{{}}, []time.Duration{0, reload, 2 * reload}},
		"第一次没查全": {[]inventory.Snapshot{incomplete, {}}, []time.Duration{0, time.Minute, time.Minute + reload, time.Minute + 2*reload}},
		"一直没查全":  {[]inventory.Snapshot{incomplete}, []time.Duration{0, time.Minute, time.Minute + reload, time.Minute + 2*reload}},
		"后来才没查全": {[]inventory.Snapshot{{}, incomplete}, []time.Duration{0, reload, reload + time.Minute, 2*reload + time.Minute}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				startedAt := time.Now()
				var refreshes []time.Duration
				startScheduler(t, newTestScheduler(t, testSchedulerOptions{now: time.Now, refresher: &fakeRefresher{
					refreshFunc: func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
						snapshot := test.snapshots[min(len(refreshes), len(test.snapshots)-1)]
						refreshes = append(refreshes, time.Since(startedAt))
						return snapshot, nil
					},
				}}))

				advanceClock(2*reload + 2*time.Minute)
				if !slices.Equal(refreshes, test.want) {
					t.Fatalf("刷新时刻不匹配: got=%v want=%v", refreshes, test.want)
				}
			})
		})
	}
}

// 库存没查全又没有频道可看时，不能当成没有可挂的活动，要一直重试并留下错误
func TestIdleWithUnknownInventoryKeepsRetrying(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const recoversAt = 10*time.Minute + 30*time.Second
		startedAt := time.Now()
		var refreshes []time.Duration
		scheduler := newTestScheduler(t, testSchedulerOptions{now: time.Now, refresher: &fakeRefresher{
			refreshFunc: func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
				elapsed := time.Since(startedAt)
				refreshes = append(refreshes, elapsed)
				return inventory.Snapshot{StartedUnknown: elapsed < recoversAt}, nil
			},
		}})
		startScheduler(t, scheduler)

		advanceClock(10 * time.Minute)
		if status := scheduler.StatusSnapshot(); !status.ErrorSince.Equal(startedAt) || status.LastError == "" {
			t.Fatalf("应从启动起报错: since=%v error=%q", status.ErrorSince, status.LastError)
		}
		advanceClock(5 * time.Minute)
		if status := scheduler.StatusSnapshot(); !status.ErrorSince.IsZero() || status.LastError != "" {
			t.Fatalf("恢复后应清除错误: since=%v error=%q", status.ErrorSince, status.LastError)
		}
		if len(refreshes) != 12 || refreshes[11] != 11*time.Minute {
			t.Fatalf("应每分钟重试到恢复为止: %v", refreshes)
		}
	})
}

// 频道查询一直失败时每次重试都会再次空闲，不能把库存刷新越推越晚，也不能盖掉真正的失败原因
func TestRepeatedIdleKeepsScheduledRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		scheduler := newTestScheduler(t, testSchedulerOptions{now: time.Now})
		scheduler.snapshot = inventory.Snapshot{StartedUnknown: true}
		refreshAt := time.Now().Add(scheduler.errorRetryDelay)
		scheduler.retryLater(StateChannelsFetch, errors.New("目录故障"))

		for range 5 {
			scheduler.idle()
			time.Sleep(10 * time.Second)
		}
		if got := scheduler.pending[StateInventoryFetch]; !got.Equal(refreshAt) {
			t.Fatalf("库存刷新应仍排在 %s，实际 %s", refreshAt, got)
		}
		if got := scheduler.StatusSnapshot().LastError; got != "目录故障" {
			t.Fatalf("应保留真正的失败原因，实际 %q", got)
		}
	})
}

// 看满后没有收到认领推送，去取认领 ID 的那次刷新没查全，不能等到定时刷新才接着挂
func TestClaimIsNotDelayedByIncompleteRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const required = 65 * time.Minute
		backend := newPriorityBackend(0)
		backend.channels = map[int64]liveChannel{1: {game: apex, viewers: 900}}
		backend.campaigns = campaignsFor(apex)
		backend.chain = dropChain{count: 2, minutes: int(required.Minutes())}
		backend.incomplete = []string{"campaign-apex"}
		backend.incompleteOutage = outage{from: required - time.Minute, to: required + 150*time.Second}
		backend.start(t)

		advanceClock(required + 5*time.Second)
		backend.pubsub.push(t, "user-drop-events.1", `{"type":"drop-progress","data":{"drop_id":"campaign-apex-drop","current_progress_min":65,"required_progress_min":65}}`)
		advanceClock(DefaultErrorRetryDelay + 3*time.Minute)
		if claimed := backend.claimedDrops("campaign-apex"); claimed != 1 {
			t.Fatalf("应已领到第一个掉宝，实际领到 %d 个\n%s", claimed, backend.logs)
		}
	})
}
