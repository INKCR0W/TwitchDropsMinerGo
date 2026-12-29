package scheduler

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/inventory"
)

func TestClaimWhileIdleUnlocksNextDrop(t *testing.T) {
	t.Parallel()
	const pushedAt = 10 * time.Minute
	const claimedAt = pushedAt + 500*time.Millisecond
	const refreshDelay = 9 * time.Second
	for name, test := range map[string]struct {
		inventoryLag  time.Duration
		pushes        int
		wantRefreshes []time.Duration
	}{
		"库存已反映领取":      {pushes: 1, wantRefreshes: []time.Duration{0, claimedAt}},
		"库存还没反映领取":     {pushes: 1, inventoryLag: time.Minute, wantRefreshes: []time.Duration{0, claimedAt}},
		"连续两次刷新都没反映领取": {pushes: 2, inventoryLag: time.Minute, wantRefreshes: []time.Duration{0, claimedAt, claimedAt + refreshDelay}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &claimChainBackend{
					firstDropFullAt: -time.Hour,
					refreshDelay:    refreshDelay,
					inventoryLag:    test.inventoryLag,
					claimDelay:      claimedAt - pushedAt,
				}
				scheduler := backend.start(t)

				advanceClock(pushedAt)
				if state := scheduler.StatusSnapshot().State; state != StateIdle {
					t.Fatalf("前置条件: 等待认领时应空闲: %s", state)
				}
				backend.issueClaim()
				for range test.pushes {
					if err := pushDropClaim(t, scheduler); err != nil {
						t.Fatalf("处理认领推送失败: %v", err)
					}
				}

				backend.assertKeepsWatching(t, claimedAt)
				assertFirstDrop(t, scheduler, true)
				backend.assertRequests(t, test.pushes, test.wantRefreshes...)
			})
		})
	}
}

func TestClaimDuringRefreshKeepsWatchingNextDrop(t *testing.T) {
	t.Parallel()
	// 库存数据取自 1m10s，1m19s 才返回
	const refreshAt = time.Minute + 10*time.Second
	for name, test := range map[string]struct {
		pushedAfter  time.Duration
		inventoryLag time.Duration
		wantClaims   int
	}{
		"刷新返回前已处理完事件": {pushedAfter: 2 * time.Second, wantClaims: 1},
		"等待掉宝切换时刷新返回": {pushedAfter: 6 * time.Second, wantClaims: 1},
		// 推送的认领还没有结果，刷新也会领一次
		"认领请求途中刷新返回":  {pushedAfter: 8700 * time.Millisecond, wantClaims: 2},
		"之后的库存仍没反映领取": {pushedAfter: 8700 * time.Millisecond, inventoryLag: time.Minute, wantClaims: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &claimChainBackend{
					firstDropFullAt: 5 * time.Second,
					refreshDelay:    9 * time.Second,
					inventoryLag:    test.inventoryLag,
					claimDelay:      500 * time.Millisecond,
				}
				scheduler := backend.start(t)

				advanceClock(refreshAt)
				if watching := scheduler.WatchingChannelID(); watching != claimTestChannelID {
					t.Fatalf("前置条件: 刷新前应在观看: %d", watching)
				}
				scheduler.Reload()
				advanceClock(test.pushedAfter)
				backend.issueClaim()
				if err := pushDropClaim(t, scheduler); err != nil {
					t.Fatalf("处理认领推送失败: %v", err)
				}

				backend.assertKeepsWatching(t, refreshAt)
				assertFirstDrop(t, scheduler, true)
				backend.assertRequests(t, test.wantClaims, 0, refreshAt)
			})
		})
	}
}

func TestRefreshedClaimIDOverridesEarlierClaim(t *testing.T) {
	t.Parallel()
	for name, withheld := range map[string]bool{"再次领取成功": false, "再次领取没有发放": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &claimChainBackend{firstDropFullAt: 5 * time.Second, refreshDelay: 9 * time.Second}
				scheduler := backend.start(t)

				advanceClock(time.Minute)
				backend.issueClaim()
				advanceClock(time.Second)
				scheduler.Reload()
				advanceClock(2 * time.Second)
				if err := pushDropClaim(t, scheduler); err != nil {
					t.Fatalf("处理认领推送失败: %v", err)
				}
				assertFirstDrop(t, scheduler, true)
				backend.setWithheld(withheld)
				advanceClock(5 * time.Second)

				assertFirstDrop(t, scheduler, !withheld)
				backend.assertRequests(t, 2, 0, time.Minute+time.Second)
			})
		})
	}
}

func TestWithheldClaimIsNeverRecordedAsClaimed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimChainBackend{
			firstDropFullAt: 5 * time.Second,
			refreshDelay:    9 * time.Second,
			claimDelay:      500 * time.Millisecond,
			withheld:        true,
		}
		scheduler := backend.start(t)

		advanceClock(time.Minute)
		scheduler.Reload()
		advanceClock(2 * time.Second)
		backend.issueClaim()
		if err := pushDropClaim(t, scheduler); err != nil {
			t.Fatalf("处理认领推送失败: %v", err)
		}
		// 推送、途中返回的刷新、处理完事件后的刷新各领一次
		assertFirstDrop(t, scheduler, false)
		advanceClock(10 * time.Minute)
		assertFirstDrop(t, scheduler, false)
		backend.assertRequests(t, 3, 0, time.Minute, time.Minute+22500*time.Millisecond)

		backend.setWithheld(false)
		advanceClock(11 * time.Minute)
		assertFirstDrop(t, scheduler, true)
		backend.assertKeepsWatching(t, backend.claimedAt)
	})
}

func TestInferredClaimFollowsInventory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// 没有进度数据时，库存按奖励推断为已领取且不带认领 ID，挂过同活动的其他掉宝后才返回实际状态
		inferred := domain.TimedDropSpec{ID: claimTestDropID, IsClaimed: true}
		unclaimed := domain.TimedDropSpec{ID: claimTestDropID}
		withheld := domain.TimedDropSpec{ID: claimTestDropID, ClaimID: claimTestInstance}

		current := inferred
		backend := &claimChainBackend{startedAt: time.Now(), withheld: true}
		scheduler := startScheduler(t, newTestScheduler(t, testSchedulerOptions{
			now:       time.Now,
			gqlClient: &fakeGQLClient{doFunc: backend.Do},
			refresher: &fakeRefresher{refreshFunc: func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
				now := time.Now()
				return snapshotFromCampaigns(mustCampaign(t, campaignSpecWithDrop("campaign-claim", domain.Game{ID: 1, Name: "Rust"}, now.Add(-time.Hour), now.Add(time.Hour), nil, current))), nil
			}},
		}))
		assertFirstDrop(t, scheduler, true)

		// 领取没有发放的掉宝，之后被误推断为已领取也不能一直保留
		for _, current = range []domain.TimedDropSpec{unclaimed, withheld, inferred, unclaimed} {
			scheduler.Reload()
			assertFirstDrop(t, scheduler, current.IsClaimed)
		}
		backend.assertRequests(t, 1)
	})
}

func TestPushedClaimOverridesInferredClaim(t *testing.T) {
	t.Parallel()
	for name, claimErr := range map[string]error{"没有发放": nil, "请求失败": errors.New("connection reset")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &claimChainBackend{
					firstDropFullAt: 5 * time.Second,
					refreshDelay:    9 * time.Second,
					inferredClaim:   true,
					withheld:        true,
					claimErr:        claimErr,
				}
				scheduler := backend.start(t)
				advanceClock(time.Minute)
				assertFirstDrop(t, scheduler, true)

				scheduler.Reload()
				advanceClock(2 * time.Second)
				backend.issueClaim()
				if err := pushDropClaim(t, scheduler); !errors.Is(err, claimErr) {
					t.Fatalf("处理认领推送的结果不匹配: got=%v want=%v", err, claimErr)
				}
				advanceClock(7 * time.Second)
				assertFirstDrop(t, scheduler, false)
			})
		})
	}
}

func TestFailedClaimPushIsRetriedByRefresh(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		inventoryLag time.Duration
		nextUnlocked bool
	}{
		"库存已有认领 ID":    {},
		"库存还没有认领 ID":   {inventoryLag: 90 * time.Second},
		"活动里还有别的掉宝可以挂": {nextUnlocked: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const pushedAt = 30 * time.Second
				const retriedAt = pushedAt + DefaultErrorRetryDelay
				backend := &claimChainBackend{
					firstDropFullAt: 5 * time.Second,
					refreshDelay:    9 * time.Second,
					inventoryLag:    test.inventoryLag,
					nextUnlocked:    test.nextUnlocked,
				}
				scheduler := backend.start(t)
				advanceClock(pushedAt)

				claimErr := errors.New("connection reset")
				backend.failClaims(claimErr)
				backend.issueClaim()
				if err := pushDropClaim(t, scheduler); !errors.Is(err, claimErr) {
					t.Fatalf("应返回请求错误，实际为 %v", err)
				}
				advanceClock(30 * time.Second)
				backend.failClaims(nil)
				advanceClock(retriedAt - backend.elapsed())

				backend.assertKeepsWatching(t, retriedAt)
				assertFirstDrop(t, scheduler, true)
				backend.assertRequests(t, 2, 0, retriedAt)

				// 已确认领取的掉宝再收到同一事件时，请求失败不改变结论
				backend.failClaims(claimErr)
				if err := pushDropClaim(t, scheduler); !errors.Is(err, claimErr) {
					t.Fatalf("应返回请求错误，实际为 %v", err)
				}
				assertFirstDrop(t, scheduler, true)
			})
		})
	}
}

func TestClaimedInventoryOverridesKnownClaimID(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const pushedAt = 30 * time.Second
		const refreshedAt = pushedAt + DefaultErrorRetryDelay
		backend := &claimChainBackend{firstDropFullAt: 5 * time.Second, refreshDelay: 9 * time.Second}
		scheduler := backend.start(t)
		advanceClock(pushedAt)

		// 领取请求一直失败，用户改在网页上领取
		claimErr := errors.New("failed integrity check")
		backend.failClaims(claimErr)
		backend.issueClaim()
		if err := pushDropClaim(t, scheduler); !errors.Is(err, claimErr) {
			t.Fatalf("应返回请求错误，实际为 %v", err)
		}
		backend.claimOnWebsite()
		advanceClock(DefaultErrorRetryDelay)

		backend.assertKeepsWatching(t, refreshedAt)
		assertFirstDrop(t, scheduler, true)
		backend.assertRequests(t, 1, 0, refreshedAt)
	})
}
