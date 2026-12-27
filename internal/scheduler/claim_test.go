package scheduler

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/pubsub"
)

func runClaimScheduler(t *testing.T, backend *claimBackend) (*Scheduler, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	scheduler := newTestScheduler(t, testSchedulerOptions{
		logger:    logs.logger(),
		refresher: backend,
		gqlClient: backend,
		now:       time.Now,
	})
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(t.Context()) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Errorf("Run 返回错误: %v", err)
		}
	})
	synctest.Wait()
	return scheduler, logs
}

func advanceClock(elapsed time.Duration) {
	time.Sleep(elapsed)
	synctest.Wait()
}

func pushDropClaim(t *testing.T, scheduler *Scheduler) error {
	t.Helper()
	err := scheduler.handleDropEvent(t.Context(), pubsub.Event{
		Topic:   pubsub.MustNewTopic(pubsub.CategoryUser, pubsub.TopicDrops, 1, nil),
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
		assertLogCount(t, logs, 3, "待认领掉宝处理完成", "claimed_count=0", "failed_count=1")
		assertLogCount(t, logs, 0, "认领掉宝成功")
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
		assertLogCount(t, logs, 1, "认领掉宝成功", "campaign_id=campaign-claim", "drop_id="+claimTestDropID, `campaign="Rust Kickoff"`, "drop=Facemask")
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
		assertLogCount(t, logs, 1, "待认领掉宝处理完成", "failed_count=1")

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
		"Twitch 服务端错误": {&claimBackend{linked: true, serverError: true}, "server error"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				scheduler, logs := runClaimScheduler(t, test.backend)

				advanceClock(50 * time.Minute)
				assertClaimState(t, scheduler, test.backend, 3, false)
				assertLogCount(t, logs, 3, "level=WARN", "认领掉宝失败", test.reason)
				assertLogCount(t, logs, 3, "待认领掉宝处理完成", "failed_count=1")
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
		assertLogCount(t, logs, 1, "认领掉宝成功", "campaign_id=campaign-claim", "drop_id="+claimTestDropID, `campaign="Rust Kickoff"`, "drop=Facemask")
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
		assertLogCount(t, logs, 0, "认领掉宝成功")
	})
}
