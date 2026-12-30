package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/inventory"
)

func TestParseClaimOutcome(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		rewards string
		want    claimOutcome
	}{
		"已发放": {
			`{"status":"ELIGIBLE_FOR_ALL","isUserAccountConnected":true,"dropType":{"id":"drop","campaign":{"id":"campaign"}}}`,
			claimOutcome{claimGranted, "ELIGIBLE_FOR_ALL"},
		},
		"未关联账号的徽章已发放": {
			`{"status":"ELIGIBLE_FOR_ALL","isUserAccountConnected":false,"dropType":{"id":"drop"}}`,
			claimOutcome{claimGranted, "ELIGIBLE_FOR_ALL"},
		},
		"没有返回 dropType": {
			`{"status":"ELIGIBLE_FOR_ALL"}`,
			claimOutcome{claimGranted, "ELIGIBLE_FOR_ALL"},
		},
		"此前已领取": {
			`{"status":"DROP_INSTANCE_ALREADY_CLAIMED"}`,
			claimOutcome{claimGranted, "DROP_INSTANCE_ALREADY_CLAIMED"},
		},
		"未发放": {
			`{"status":"ELIGIBLE_FOR_ALL","isUserAccountConnected":false,"dropType":{"id":"","campaign":{"id":"","detailsURL":""}}}`,
			claimOutcome{claimWithheld, "ELIGIBLE_FOR_ALL"},
		},
		"dropType 为 null": {
			`{"status":"ELIGIBLE_FOR_ALL","dropType":null}`,
			claimOutcome{claimWithheld, "ELIGIBLE_FOR_ALL"},
		},
		"其他 status": {
			`{"status":"INELIGIBLE"}`,
			claimOutcome{claimRejected, "INELIGIBLE"},
		},
		"claimDropRewards 为 null": {
			`null`,
			claimOutcome{claimRejected, ""},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var rewards map[string]any
			if err := json.Unmarshal([]byte(test.rewards), &rewards); err != nil {
				t.Fatalf("解析样本失败: %v", err)
			}
			response := gql.Response{Data: map[string]any{"claimDropRewards": rewards}}
			if got, err := parseClaimOutcome(response, nil); got != test.want || err != nil {
				t.Fatalf("认领结果不匹配: got=%+v want=%+v err=%v", got, test.want, err)
			}
		})
	}
}

func TestRequestErrorDoesNotRepeatWithheldWarning(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &claimBackend{}
		scheduler, logs := runClaimScheduler(t, backend)
		synctest.Wait()

		backend.update(func(b *claimBackend) { b.requestErr = errors.New("connection reset") })
		advanceClock(25 * time.Minute)
		backend.update(func(b *claimBackend) { b.requestErr = nil })
		advanceClock(20 * time.Minute)

		assertClaimState(t, scheduler, backend, 3, false)
		assertLogCount(t, logs, 1, "level=WARN", "scheduler.claim_failed")
		assertLogCount(t, logs, 1, "level=WARN", "scheduler.claim_withheld")
	})
}

func TestClaimFailureIgnoresCancellation(t *testing.T) {
	t.Parallel()
	for name, canceled := range map[string]bool{"外层取消": true, "请求自己超时": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				scheduler := newTestScheduler(t, testSchedulerOptions{
					now: time.Now,
					gqlClient: grantingGQLClient(func(ctx context.Context, _ gql.Operation) error {
						if canceled {
							cancel()
						}
						return sleepContext(ctx, time.Hour)
					}),
				})
				snapshot, err := (&claimBackend{}).Refresh(ctx, inventory.RefreshOptions{})
				if err != nil {
					t.Fatal(err)
				}
				scheduler.snapshot = snapshot

				if _, err := scheduler.claimDrop(ctx, snapshot.Drops[claimTestDropID]); err == nil {
					t.Fatal("前置条件: 领取应失败")
				}
				if failure := scheduler.StatusSnapshot().ClaimFailure; failure.Since.IsZero() != canceled {
					t.Fatalf("领取失败的记录不匹配: %+v", failure)
				}
			})
		})
	}
}
