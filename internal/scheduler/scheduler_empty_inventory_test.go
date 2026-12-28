package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/inventory"
)

func TestRunRetriesAfterEmptySuccessfulInventory(t *testing.T) {
	t.Parallel()
	for name, initiallyNonempty := range map[string]bool{"empty-first": false, "nonempty-then-empty": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				failedCall := int32(2)
				if initiallyNonempty {
					failedCall++
				}
				var calls atomic.Int32
				refresher := &fakeRefresher{refreshFunc: func(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
					switch call := calls.Add(1); {
					case call == failedCall:
						return inventory.Snapshot{}, errOutage
					case call == 1 && initiallyNonempty:
						now := time.Now()
						completed := mustCampaign(t, campaignSpec(now, "completed", domain.Game{ID: 1, Name: "Game"}, now.Add(-time.Hour), now.Add(time.Hour), nil))
						completed.Drop("completed-drop").MarkClaimed()
						return snapshotFromCampaigns(completed), nil
					default:
						return snapshotFromCampaigns(), nil
					}
				}}
				scheduler := startScheduler(t, newTestScheduler(t, testSchedulerOptions{refresher: refresher, now: time.Now}))

				advanceClock(time.Duration(failedCall-1) * DefaultMaintenanceReload)
				if status := scheduler.StatusSnapshot(); calls.Load() != failedCall || status.LastError == "" {
					t.Fatalf("前置条件: 装载空库存后的刷新应失败: calls=%d LastError=%q", calls.Load(), status.LastError)
				}
				advanceClock(DefaultErrorRetryDelay)
				if status := scheduler.StatusSnapshot(); calls.Load() != failedCall+1 || status.LastError != "" {
					t.Fatalf("成功装载空库存后应重试恢复: calls=%d LastError=%q", calls.Load(), status.LastError)
				}
			})
		})
	}
}
