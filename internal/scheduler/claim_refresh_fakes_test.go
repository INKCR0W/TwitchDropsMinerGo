package scheduler

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/inventory"
)

const (
	nextTestDropID     = "campaign-claim-next"
	claimTestChannelID = 11
)

// claimChainBackend 模拟 Twitch 上先后解锁的两个掉宝：第一个看满后生成认领实例，领取后才能挂第二个。
// 时刻都用启动后经过的时长表示
type claimChainBackend struct {
	firstDropFullAt time.Duration
	refreshDelay    time.Duration // 库存数据取自刷新开始时，过这么久才返回
	inventoryLag    time.Duration // 库存数据比实际情况落后多久
	hidesClaimedID  bool          // 库存显示已领取后不再带认领 ID
	claimDelay      time.Duration
	inferredClaim   bool // 首次刷新没有进度数据，按奖励推断第一个掉宝已领取
	nextUnlocked    bool // 第二个掉宝不用等第一个领取

	startedAt time.Time
	logs      *logBuffer

	mu         sync.Mutex
	withheld   bool
	claimErr   error
	issuedAt   time.Duration
	claimedAt  time.Duration
	claims     int
	refreshes  []time.Duration
	heartbeats []time.Duration
}

func (b *claimChainBackend) start(t *testing.T) *Scheduler {
	t.Helper()
	b.startedAt = time.Now()
	b.logs = &logBuffer{}
	tracker := newFakeTracker()
	tracker.sendWatchFunc = func(context.Context, int64) (bool, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.heartbeats = append(b.heartbeats, b.elapsed())
		return true, nil
	}
	return startScheduler(t, newTestScheduler(t, testSchedulerOptions{
		logger:    b.logs.logger(),
		refresher: b,
		gqlClient: &fakeGQLClient{doFunc: b.Do},
		tracker:   tracker,
		now:       time.Now,
	}))
}

func (b *claimChainBackend) elapsed() time.Duration {
	return time.Since(b.startedAt)
}

// issueClaim 生成第一个掉宝的认领实例，推送由测试另外发送
func (b *claimChainBackend) issueClaim() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.issuedAt = b.elapsed()
}

// claimOnWebsite 模拟用户在网页上领取，之后库存显示已领取，不再带认领 ID
func (b *claimChainBackend) claimOnWebsite() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.claimedAt, b.issuedAt = b.elapsed(), 0
}

func (b *claimChainBackend) setWithheld(withheld bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.withheld = withheld
}

func (b *claimChainBackend) setInventoryLag(lag time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inventoryLag = lag
}

func (b *claimChainBackend) failClaims(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.claimErr = err
}

func (b *claimChainBackend) Refresh(ctx context.Context, _ inventory.RefreshOptions) (inventory.Snapshot, error) {
	b.mu.Lock()
	b.refreshes = append(b.refreshes, b.elapsed())
	spec := b.campaignAt(b.elapsed() - b.inventoryLag)
	if b.inferredClaim && len(b.refreshes) == 1 {
		spec.Drops[0].IsClaimed, spec.Drops[0].RealCurrentMinutes = true, 0
	}
	b.mu.Unlock()

	if err := sleepContext(ctx, b.refreshDelay); err != nil {
		return inventory.Snapshot{}, err
	}
	campaign, err := domain.NewCampaign(spec)
	if err != nil {
		return inventory.Snapshot{}, err
	}
	return snapshotFromCampaigns(campaign), nil
}

func (b *claimChainBackend) campaignAt(at time.Duration) domain.CampaignSpec {
	first := domain.TimedDropSpec{ID: claimTestDropID, RequiredMinutes: 30, RealCurrentMinutes: b.firstDropMinutes(at)}
	if b.issuedAt > 0 && b.issuedAt <= at {
		first.ClaimID = claimTestInstance
	}
	first.IsClaimed = b.claimedAt > 0 && b.claimedAt <= at
	if first.IsClaimed && b.hidesClaimedID {
		first.ClaimID = ""
	}

	startsAt, endsAt := b.startedAt.Add(-time.Hour), b.startedAt.Add(72*time.Hour)
	spec := campaignSpecWithDrop("campaign-claim", domain.Game{ID: 1, Name: "Rust"}, startsAt, endsAt, nil, first)
	spec.Drops = append(spec.Drops, domain.TimedDropSpec{
		ID:                  nextTestDropID,
		Name:                nextTestDropID,
		Benefits:            spec.Drops[0].Benefits,
		StartsAt:            startsAt,
		EndsAt:              endsAt,
		RequiredMinutes:     1440,
		RealCurrentMinutes:  b.nextDropMinutes(at),
		PreconditionDropIDs: []string{claimTestDropID},
	})
	if b.nextUnlocked {
		spec.Drops[1].PreconditionDropIDs = nil
	}
	return spec
}

func (b *claimChainBackend) firstDropMinutes(at time.Duration) int {
	if at < b.firstDropFullAt {
		return 28
	}
	return 30
}

func (b *claimChainBackend) nextDropMinutes(at time.Duration) int {
	if b.claimedAt == 0 || at < b.claimedAt {
		return 0
	}
	return int((at - b.claimedAt).Minutes())
}

func (b *claimChainBackend) Do(ctx context.Context, operation gql.Operation) (gql.Response, error) {
	switch operation.OperationName {
	case "DirectoryPage_Game":
		id := strconv.Itoa(claimTestChannelID)
		return gql.Response{Data: map[string]any{"game": map[string]any{"streams": map[string]any{"edges": []any{
			map[string]any{"node": map[string]any{
				"id":           id,
				"viewersCount": 900,
				"game":         map[string]any{"id": "1", "displayName": "Rust"},
				"broadcaster":  map[string]any{"id": id, "login": id, "displayName": id},
			}},
		}}}}}, nil
	case "DropCurrentSessionContext":
		dropID, minutes := b.currentDrop()
		return currentDropResponse(dropID, minutes), nil
	case "DropsPage_ClaimDropRewards":
		if err := sleepContext(ctx, b.claimDelay); err != nil {
			return gql.Response{}, err
		}
		rewards, err := b.claimFirstDrop()
		if err != nil {
			return gql.Response{}, err
		}
		return gql.Response{Data: map[string]any{"claimDropRewards": rewards}}, nil
	default:
		return gql.Response{}, nil
	}
}

func (b *claimChainBackend) currentDrop() (string, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.claimedAt == 0 {
		return claimTestDropID, b.firstDropMinutes(b.elapsed())
	}
	return nextTestDropID, b.nextDropMinutes(b.elapsed())
}

func (b *claimChainBackend) claimFirstDrop() (map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.claims++
	switch {
	case b.claimErr != nil:
		return nil, b.claimErr
	case b.withheld:
		return map[string]any{"status": "ELIGIBLE_FOR_ALL", "dropType": map[string]any{"id": ""}}, nil
	case b.claimedAt > 0:
		return map[string]any{"status": "DROP_INSTANCE_ALREADY_CLAIMED"}, nil
	}
	b.claimedAt = b.elapsed()
	return map[string]any{"status": "ELIGIBLE_FOR_ALL", "dropType": map[string]any{"id": claimTestDropID}}, nil
}

func currentDropResponse(dropID string, minutes int) gql.Response {
	return gql.Response{Data: map[string]any{"currentUser": map[string]any{"dropCurrentSession": map[string]any{
		"dropID":                dropID,
		"currentMinutesWatched": minutes,
	}}}}
}

// assertRequests 核对认领次数和每次刷新的开始时刻
func (b *claimChainBackend) assertRequests(t *testing.T, wantClaims int, wantRefreshes ...time.Duration) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.claims != wantClaims || !slices.Equal(b.refreshes, wantRefreshes) {
		t.Fatalf("请求不匹配: claims=%d want=%d refreshes=%v want=%v\n%s", b.claims, wantClaims, b.refreshes, wantRefreshes, b.logs)
	}
}

// assertKeepsWatching 再过 15 分钟，核对 since 之后没有长时间停看
func (b *claimChainBackend) assertKeepsWatching(t *testing.T, since time.Duration) {
	t.Helper()
	advanceClock(15 * time.Minute)
	b.mu.Lock()
	defer b.mu.Unlock()
	maxGap, last := time.Duration(0), since
	for _, sentAt := range append(slices.Clone(b.heartbeats), b.elapsed()) {
		if sentAt >= since {
			maxGap, last = max(maxGap, sentAt-last), sentAt
		}
	}
	if maxGap > 40*time.Second {
		t.Fatalf("领取后应持续观看，实际停了 %s\n%s", maxGap, b.logs)
	}
}

// assertFirstDrop 核对调度器记录的第一个掉宝是否已领取
func assertFirstDrop(t *testing.T, scheduler *Scheduler, wantClaimed bool) {
	t.Helper()
	synctest.Wait()
	if claimed := scheduler.snapshotCopy().Drops[claimTestDropID].IsClaimed; claimed != wantClaimed {
		t.Fatalf("已领取标记不匹配: got=%t want=%t", claimed, wantClaimed)
	}
}
