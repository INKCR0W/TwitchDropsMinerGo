package scheduler

import (
	"context"
	"sync"
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/inventory"
)

const (
	claimTestDropID   = "campaign-claim-drop"
	claimTestLinkURL  = "https://example.com/link"
	claimTestInstance = "instance-1"
)

// claimBackend 模拟 Twitch 的库存和认领接口，只有关联账号后认领才会真正生效
type claimBackend struct {
	mu          sync.Mutex
	linked      bool
	absent      bool
	noClaimID   bool
	rejection   string
	requestErr  error
	checkFailed bool
	claimed     bool
	requests    int
}

func (b *claimBackend) update(change func(*claimBackend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(b)
}

func (b *claimBackend) requestCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.requests
}

func (b *claimBackend) Refresh(context.Context, inventory.RefreshOptions) (inventory.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.absent {
		return inventory.Snapshot{}, nil
	}
	drop := domain.TimedDropSpec{
		ID:                 claimTestDropID,
		Name:               "Facemask",
		RequiredMinutes:    30,
		RealCurrentMinutes: 30,
		IsClaimed:          b.claimed,
	}
	if !b.noClaimID {
		drop.ClaimID = claimTestInstance
	}
	now := time.Now()
	spec := campaignSpecWithDrop("campaign-claim", domain.Game{ID: 1, Name: "Rust"}, now.Add(-time.Hour), now.Add(48*time.Hour), nil, drop)
	spec.Name = "Rust Kickoff"
	spec.Linked = b.linked
	spec.LinkURL = claimTestLinkURL
	campaign, err := domain.NewCampaign(spec)
	if err != nil {
		return inventory.Snapshot{}, err
	}
	return snapshotFromCampaigns(campaign), nil
}

func (b *claimBackend) Do(_ context.Context, operation gql.Operation) (gql.Response, error) {
	if operation.OperationName != "DropsPage_ClaimDropRewards" {
		return gql.Response{}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	b.requests++
	if b.requestErr != nil {
		return gql.Response{}, b.requestErr
	}
	if b.checkFailed {
		return gql.Response{
			Data:   map[string]any{"claimDropRewards": nil},
			Errors: []gql.ResponseError{{Message: "failed integrity check", Path: []any{"claimDropRewards"}}},
		}, nil
	}
	rewards := map[string]any{"status": b.rejection}
	if b.rejection == "" {
		b.claimed = b.linked
		dropTypeID := ""
		if b.linked {
			dropTypeID = claimTestDropID
		}
		rewards = map[string]any{
			"status":                 "ELIGIBLE_FOR_ALL",
			"isUserAccountConnected": b.linked,
			"dropType":               map[string]any{"id": dropTypeID},
		}
	}
	return gql.Response{Data: map[string]any{"claimDropRewards": rewards}}, nil
}

// grantingGQLClient 先交给 request 处理，未返回错误的请求都视为领取成功
func grantingGQLClient(request func(context.Context, gql.Operation) error) *fakeGQLClient {
	return &fakeGQLClient{doFunc: func(ctx context.Context, operation gql.Operation) (gql.Response, error) {
		if err := request(ctx, operation); err != nil {
			return gql.Response{}, err
		}
		return gql.Response{Data: map[string]any{"claimDropRewards": map[string]any{"status": "ELIGIBLE_FOR_ALL"}}}, nil
	}}
}

// runClaimSweep 批量认领三个掉宝，第一个请求由 firstClaim 处理，返回用时、领到的数量和日志
func runClaimSweep(t *testing.T, ctx context.Context, quality int, firstClaim func(context.Context) error) (time.Duration, int, *logBuffer) {
	t.Helper()
	settings := config.DefaultSettings()
	settings.ConnectionQuality = quality
	logs := &logBuffer{}
	requests := 0
	scheduler := newTestScheduler(t, testSchedulerOptions{
		logger:   logs.logger(),
		settings: settings,
		now:      time.Now,
		gqlClient: grantingGQLClient(func(ctx context.Context, _ gql.Operation) error {
			requests++
			if requests == 1 {
				return firstClaim(ctx)
			}
			return nil
		}),
	})

	startedAt := time.Now()
	var campaigns []*domain.DropsCampaign
	for _, id := range []string{"campaign-1", "campaign-2", "campaign-3"} {
		drop := domain.TimedDropSpec{RequiredMinutes: 30, RealCurrentMinutes: 30, ClaimID: id}
		campaigns = append(campaigns, mustCampaign(t, campaignSpecWithDrop(id, domain.Game{ID: 1, Name: "Rust"}, startedAt.Add(-time.Hour), startedAt.Add(time.Hour), nil, drop)))
	}
	scheduler.snapshot = snapshotFromCampaigns(campaigns...)
	scheduler.state = StateGamesUpdate

	if err := scheduler.handleGamesUpdate(ctx); err != nil {
		t.Fatalf("handleGamesUpdate 返回错误: %v", err)
	}
	if scheduler.State() != StateChannelsCleanup {
		t.Fatalf("认领结束后应进入 CHANNELS_CLEANUP: %s", scheduler.State())
	}
	claimed := 0
	for _, drop := range scheduler.snapshot.Drops {
		if drop.IsClaimed {
			claimed++
		}
	}
	return time.Since(startedAt), claimed, logs
}
