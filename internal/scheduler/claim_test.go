package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/pubsub"
)

func runClaimScheduler(t *testing.T, backend *claimBackend) (*Scheduler, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	scheduler := newTestScheduler(t, testSchedulerOptions{
		logger:    logs.logger(),
		refresher: backend,
		gqlClient: &fakeGQLClient{doFunc: backend.Do},
		now:       time.Now,
	})
	return startScheduler(t, scheduler), logs
}

func advanceClock(elapsed time.Duration) {
	time.Sleep(elapsed)
	synctest.Wait()
}

func pushDropClaim(t *testing.T, scheduler *Scheduler) error {
	t.Helper()
	err := scheduler.handleDropEvent(t.Context(), pubsub.Event{
		Message: json.RawMessage(`{"type":"drop-claim","data":{"drop_id":"campaign-claim-drop","drop_instance_id":"instance-1"}}`),
	})
	synctest.Wait()
	return err
}

func assertClaimState(t *testing.T, scheduler *Scheduler, backend *claimBackend, wantRequests int, wantClaimed bool) {
	t.Helper()
	if got := backend.requestCount(); got != wantRequests {
		t.Fatalf("认领请求次数不匹配: got=%d want=%d", got, wantRequests)
	}
	if got := scheduler.snapshotCopy().Drops[claimTestDropID].IsClaimed; got != wantClaimed {
		t.Fatalf("已领取标记不匹配: got=%t want=%t", got, wantClaimed)
	}
}

func assertLogCount(t *testing.T, logs *logBuffer, want int, parts ...string) {
	t.Helper()
	got := 0
	for line := range strings.Lines(logs.String()) {
		matched := true
		for _, part := range parts {
			matched = matched && strings.Contains(line, part)
		}
		if matched {
			got++
		}
	}
	if got != want {
		t.Fatalf("包含 %q 的日志行数不匹配: got=%d want=%d\n%s", parts, got, want, logs.String())
	}
}

func TestWithheldDropRetriesOnEveryRefreshAndWarnsOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimBackend{}
		scheduler, logs := runClaimScheduler(t, backend)

		advanceClock(50 * time.Minute)
		assertClaimState(t, scheduler, backend, 3, false)
		assertLogCount(t, logs, 1, "level=WARN")
		assertLogCount(t, logs, 1, "level=WARN", `campaign="Rust Kickoff"`, "drop=Facemask", "link_url="+claimTestLinkURL, "ends_at=")
		assertLogCount(t, logs, 3, "scheduler.ready_drops_processed", "claimed_count=0", "failed_count=1")
		assertLogCount(t, logs, 0, "scheduler.claim_succeeded")
	})
}

func TestWithheldDropIsClaimedOnNextRefreshAfterLinking(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimBackend{}
		scheduler, logs := runClaimScheduler(t, backend)

		advanceClock(10 * time.Minute)
		backend.update(func(b *claimBackend) { b.linked = true })
		advanceClock(15 * time.Minute)

		assertClaimState(t, scheduler, backend, 2, true)
		assertLogCount(t, logs, 1, "scheduler.claim_succeeded", "campaign_id=campaign-claim", "drop_id="+claimTestDropID, `campaign="Rust Kickoff"`, "drop=Facemask")
	})
}

func TestWithheldDropIsForgottenAfterLeavingInventory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimBackend{}
		scheduler, logs := runClaimScheduler(t, backend)

		backend.update(func(b *claimBackend) { b.absent = true })
		advanceClock(25 * time.Minute)
		backend.update(func(b *claimBackend) { b.absent = false })
		advanceClock(20 * time.Minute)

		assertClaimState(t, scheduler, backend, 2, false)
		assertLogCount(t, logs, 2, "level=WARN")
	})
}

func TestRejectedClaimWarnsAgainOnlyWhenStatusChanges(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimBackend{linked: true, rejection: "INELIGIBLE"}
		scheduler, logs := runClaimScheduler(t, backend)

		assertClaimState(t, scheduler, backend, 1, false)
		assertLogCount(t, logs, 1, "level=WARN", "drop=Facemask", "status=INELIGIBLE")
		assertLogCount(t, logs, 1, "scheduler.ready_drops_processed", "failed_count=1")

		advanceClock(30 * time.Minute)
		assertClaimState(t, scheduler, backend, 2, false)
		assertLogCount(t, logs, 1, "level=WARN")

		backend.update(func(b *claimBackend) { b.rejection = "EXPIRED" })
		advanceClock(20 * time.Minute)
		assertClaimState(t, scheduler, backend, 3, false)
		assertLogCount(t, logs, 1, "level=WARN", "status=EXPIRED")
	})
}

func TestFailedClaimRequestRetriesOnEveryRefresh(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		backend *claimBackend
		reason  string
	}{
		"网络错误":         {&claimBackend{linked: true, requestErr: errors.New("connection reset")}, "connection reset"},
		"Twitch 服务端错误": {&claimBackend{linked: true, requestErr: &gql.RequestError{Message: "server error (claimDropRewards)"}}, "server error"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				scheduler, logs := runClaimScheduler(t, test.backend)

				advanceClock(50 * time.Minute)
				assertClaimState(t, scheduler, test.backend, 3, false)
				assertLogCount(t, logs, 3, "level=WARN", "scheduler.claim_failed", test.reason)
				assertLogCount(t, logs, 3, "scheduler.ready_drops_processed", "failed_count=1")
			})
		})
	}
}

func TestPushedDropClaimReturnsRequestError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		requestErr := errors.New("connection reset")
		backend := &claimBackend{linked: true, noClaimID: true, requestErr: requestErr}
		scheduler, _ := runClaimScheduler(t, backend)

		if err := pushDropClaim(t, scheduler); !errors.Is(err, requestErr) {
			t.Fatalf("应返回请求错误，实际为 %v", err)
		}
		assertClaimState(t, scheduler, backend, 1, false)
		// 刷新时会再领一次
		advanceClock(DefaultErrorRetryDelay)
		assertClaimState(t, scheduler, backend, 2, false)
	})
}

func TestPushedDropClaimLogsSuccess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimBackend{linked: true, noClaimID: true}
		scheduler, logs := runClaimScheduler(t, backend)

		if err := pushDropClaim(t, scheduler); err != nil {
			t.Fatalf("处理认领推送失败: %v", err)
		}
		assertClaimState(t, scheduler, backend, 1, true)
		assertLogCount(t, logs, 1, "scheduler.claim_succeeded", "campaign_id=campaign-claim", "drop_id="+claimTestDropID, `campaign="Rust Kickoff"`, "drop=Facemask")
	})
}

func TestPushedDropClaimDoesNotRepeatWithheldWarning(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimBackend{}
		scheduler, logs := runClaimScheduler(t, backend)

		if err := pushDropClaim(t, scheduler); err != nil {
			t.Fatalf("处理认领推送失败: %v", err)
		}
		assertClaimState(t, scheduler, backend, 3, false)
		assertLogCount(t, logs, 1, "level=WARN")
		assertLogCount(t, logs, 0, "scheduler.claim_succeeded")
	})
}

func TestClaimTimeoutDoesNotBlockRemainingDrops(t *testing.T) {
	t.Parallel()
	stall := func(ctx context.Context) error { return sleepContext(ctx, time.Hour) }
	for name, test := range map[string]struct {
		quality     int
		firstClaim  func(context.Context) error
		wantElapsed time.Duration
	}{
		"请求一直不返回":                     {1, stall, 30 * time.Second},
		"时间上限随 connection_quality 放大": {3, stall, 90 * time.Second},
		"单次 HTTP 请求超时": {1, func(context.Context) error {
			return fmt.Errorf("HTTP 请求达到最大重试次数: %w", context.DeadlineExceeded)
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				elapsed, claimed, logs := runClaimSweep(t, t.Context(), test.quality, test.firstClaim)
				if elapsed != test.wantElapsed || claimed != 2 {
					t.Fatalf("批量认领结果不匹配: elapsed=%s want=%s claimed=%d want=2\n%s", elapsed, test.wantElapsed, claimed, logs)
				}
				assertLogCount(t, logs, 1, "level=WARN", "scheduler.claim_failed", "drop_id=campaign-1-drop")
				assertLogCount(t, logs, 1, "scheduler.ready_drops_processed", "claimed_count=2", "failed_count=1")
			})
		})
	}
}

func TestCanceledContextStopsClaimSweep(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		elapsed, claimed, logs := runClaimSweep(t, ctx, 1, func(ctx context.Context) error {
			cancel()
			return sleepContext(ctx, time.Hour)
		})
		if elapsed != 0 || claimed != 0 {
			t.Fatalf("停机后不应继续认领: elapsed=%s claimed=%d", elapsed, claimed)
		}
		assertLogCount(t, logs, 0, "level=WARN")
	})
}

func TestPushedDropClaimReturnsWhenRequestStalls(t *testing.T) {
	t.Parallel()
	for stalledOperation, test := range map[string]struct {
		wantElapsed   time.Duration
		wantErr       error
		wantRefreshIn time.Duration
	}{
		"DropsPage_ClaimDropRewards": {30 * time.Second, context.DeadlineExceeded, DefaultErrorRetryDelay},
		"DropCurrentSessionContext":  {4*time.Second + DefaultWatchInterval, nil, 0},
	} {
		t.Run(stalledOperation, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				scheduler := newTestScheduler(t, testSchedulerOptions{
					now: time.Now,
					gqlClient: grantingGQLClient(func(ctx context.Context, operation gql.Operation) error {
						if operation.OperationName == stalledOperation {
							return sleepContext(ctx, time.Hour)
						}
						return nil
					}),
				})
				startedAt := time.Now()
				scheduler.snapshot = snapshotFromCampaigns(mustCampaign(t, campaignSpec(startedAt, "campaign-claim", domain.Game{ID: 1, Name: "Rust"}, startedAt.Add(-time.Hour), startedAt.Add(time.Hour), nil)))
				trackChannels(scheduler, domain.Channel{ID: 9, Login: "watching"})
				scheduler.watchingChannelID = 9

				err := pushDropClaim(t, scheduler)
				if elapsed := time.Since(startedAt); elapsed != test.wantElapsed || !errors.Is(err, test.wantErr) {
					t.Fatalf("请求卡住时应到时返回: elapsed=%s want=%s err=%v", elapsed, test.wantElapsed, err)
				}
				if refreshIn := time.Until(scheduler.pending[StateInventoryFetch]); refreshIn != test.wantRefreshIn {
					t.Fatalf("刷新的时刻不匹配: got=%s want=%s", refreshIn, test.wantRefreshIn)
				}
			})
		})
	}
}
