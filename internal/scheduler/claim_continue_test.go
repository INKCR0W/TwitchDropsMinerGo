package scheduler

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/inventory"
)

func TestClaimWhileWatchingOnlyRestartsWatching(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimChainBackend{claimDelay: 500 * time.Millisecond, firstDropFullAt: 5 * time.Second}
		scheduler := backend.start(t)

		advanceClock(5 * time.Second)
		// 重连后同一事件可能再送来一次
		for _, wantClaims := range []int{1, 2} {
			backend.issueClaim()
			if err := pushDropClaim(t, scheduler); err != nil {
				t.Fatalf("处理认领推送失败: %v", err)
			}
			if last := backend.heartbeats[len(backend.heartbeats)-1]; last != backend.elapsed() {
				t.Fatalf("事件处理完应立即重新观看: 上次心跳 %s，现在 %s", last, backend.elapsed())
			}
			assertFirstDrop(t, scheduler, true)
			backend.assertRequests(t, wantClaims, 0)
		}
		backend.assertKeepsWatching(t, 0)
		backend.assertRequests(t, 2, 0)
	})
}

func TestWithheldClaimWhileWatchingRequestsOneRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimChainBackend{claimDelay: 500 * time.Millisecond, firstDropFullAt: 5 * time.Second, withheld: true}
		scheduler := backend.start(t)

		advanceClock(5 * time.Second)
		backend.issueClaim()
		if err := pushDropClaim(t, scheduler); err != nil {
			t.Fatalf("处理认领推送失败: %v", err)
		}
		advanceClock(15 * time.Minute)

		// 第一个掉宝已看满、第二个没有解锁，等过掉宝切换后就重新规划
		assertFirstDrop(t, scheduler, false)
		backend.assertRequests(t, 2, 0, 5*time.Second+500*time.Millisecond+20*time.Second)
	})
}

func TestConfirmedClaimSurvivesOlderInventory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const claimedAt = 5 * time.Second
		backend := &claimChainBackend{firstDropFullAt: claimedAt, hidesClaimedID: true}
		scheduler := backend.start(t)

		advanceClock(claimedAt)
		backend.issueClaim()
		if err := pushDropClaim(t, scheduler); err != nil {
			t.Fatalf("处理认领推送失败: %v", err)
		}
		advanceClock(time.Minute)
		claimedInventoryAt := backend.elapsed()
		scheduler.Reload()
		assertFirstDrop(t, scheduler, true)

		advanceClock(time.Minute)
		olderInventoryAt := backend.elapsed()
		backend.setInventoryLag(olderInventoryAt - claimedAt + time.Second)
		scheduler.Reload()
		assertFirstDrop(t, scheduler, true)
		backend.assertKeepsWatching(t, claimedAt)
		backend.assertRequests(t, 1, 0, claimedInventoryAt, olderInventoryAt)
	})
}

// newClaimingScheduler 返回正在观看频道 9 的调度器，活动在 Rust 频道上领取后还能继续，currentDrop 处理 CurrentDrop 查询
func newClaimingScheduler(t *testing.T, currentDrop func(context.Context) (gql.Response, error)) (*Scheduler, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	backend := &claimChainBackend{startedAt: time.Now(), claimDelay: 500 * time.Millisecond}
	tracker := newFakeTracker()
	scheduler := newTestScheduler(t, testSchedulerOptions{
		logger:  logs.logger(),
		tracker: tracker,
		now:     time.Now,
		gqlClient: &fakeGQLClient{doFunc: func(ctx context.Context, operation gql.Operation) (gql.Response, error) {
			if operation.OperationName == "DropCurrentSessionContext" {
				return currentDrop(ctx)
			}
			return backend.Do(ctx, operation)
		}},
	})
	scheduler.snapshot = snapshotFromCampaigns(mustCampaign(t, backend.campaignAt(0)))
	for id, game := range map[int64]*domain.Game{9: &rust, 10: &apex} {
		trackChannels(scheduler, domain.Channel{ID: id, Login: "live", Stream: &domain.Stream{BroadcastID: id, Game: game, DropsEnabled: true}})
	}
	scheduler.watch(9)
	return scheduler, logs
}

func TestClaimDecidesByChannelAfterWaiting(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		before, after int64
		wantRequest   State
	}{
		"仍在看原频道":     {9, 9, noStep},
		"等待期间停看":     {9, 0, StateInventoryFetch},
		"换到不能继续的频道":  {9, 10, StateInventoryFetch},
		"换到可以继续的频道":  {10, 9, noStep},
		"一直在看其他游戏频道": {10, 10, StateInventoryFetch},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var scheduler *Scheduler
				scheduler, _ = newClaimingScheduler(t, func(context.Context) (gql.Response, error) {
					if test.after == 0 {
						scheduler.stopWatching(test.before)
					} else {
						scheduler.watch(test.after)
					}
					return currentDropResponse(nextTestDropID, 0), nil
				})
				scheduler.watch(test.before)

				if err := pushDropClaim(t, scheduler); err != nil {
					t.Fatalf("处理认领推送失败: %v", err)
				}
				if requested := requestedStep(scheduler); requested != test.wantRequest {
					t.Fatalf("请求的步骤不匹配: got=%q want=%q", requested, test.wantRequest)
				}
			})
		})
	}
}

func TestClaimWaitsForDropSwitch(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		switchedAt  time.Duration
		wantElapsed time.Duration
	}{
		"首次查询时已切换":  {0, 4500 * time.Millisecond},
		"第三次查询时已切换": {7 * time.Second, 8500 * time.Millisecond},
		"一直没有切换":    {time.Hour, 20500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				startedAt := time.Now()
				scheduler, _ := newClaimingScheduler(t, func(context.Context) (gql.Response, error) {
					if time.Since(startedAt) < test.switchedAt {
						return currentDropResponse(claimTestDropID, 30), nil
					}
					return currentDropResponse(nextTestDropID, 0), nil
				})

				if err := pushDropClaim(t, scheduler); err != nil {
					t.Fatalf("处理认领推送失败: %v", err)
				}
				if elapsed := time.Since(startedAt); elapsed != test.wantElapsed {
					t.Fatalf("等待掉宝切换的用时不匹配: got=%s want=%s", elapsed, test.wantElapsed)
				}
				if requested := requestedStep(scheduler); requested != noStep {
					t.Fatalf("活动还能继续时不应请求 %s", requested)
				}
			})
		})
	}
}

func TestClaimedDropLeavingInventoryIsReplanned(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		scheduler, _ := newClaimingScheduler(t, func(context.Context) (gql.Response, error) {
			return currentDropResponse(nextTestDropID, 0), nil
		})
		time.AfterFunc(200*time.Millisecond, func() {
			scheduler.mu.Lock()
			defer scheduler.mu.Unlock()
			scheduler.snapshot = inventory.Snapshot{}
		})

		if err := pushDropClaim(t, scheduler); err != nil {
			t.Fatalf("处理认领推送失败: %v", err)
		}
		if requested := requestedStep(scheduler); requested != StateInventoryFetch {
			t.Fatalf("活动已不在库存时应重新规划: %q", requested)
		}
	})
}

func TestShutdownInterruptsDropSwitchWait(t *testing.T) {
	t.Parallel()
	// 认领用 0.5 秒，再过 4 秒开始查询，每次查询 1 秒，两次查询间隔 2 秒
	for name, stopAfter := range map[string]time.Duration{
		"认领请求途中": 200 * time.Millisecond,
		"首次查询前":  3 * time.Second,
		"查询途中":   5 * time.Second,
		"两次查询之间": 6 * time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				startedAt := time.Now()
				scheduler, logs := newClaimingScheduler(t, func(ctx context.Context) (gql.Response, error) {
					if err := sleepContext(ctx, time.Second); err != nil {
						return gql.Response{}, err
					}
					return currentDropResponse(claimTestDropID, 30), nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(stopAfter, cancel)

				message := dropEventMessage{Data: dropEventData{DropID: claimTestDropID, DropInstanceID: claimTestInstance}}
				if err := scheduler.processDropClaim(ctx, message); !errors.Is(err, context.Canceled) {
					t.Fatalf("停机时应返回 ctx 的错误，实际为 %v", err)
				}
				if elapsed := time.Since(startedAt); elapsed != stopAfter {
					t.Fatalf("停机后应立即返回: got=%s want=%s", elapsed, stopAfter)
				}
				assertLogCount(t, logs, 0, "level=WARN")
				if requested := requestedStep(scheduler); requested != noStep {
					t.Fatalf("停机时不应再请求 %s", requested)
				}
			})
		})
	}
}
