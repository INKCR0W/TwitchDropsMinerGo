package scheduler

import (
	"context"
	"sync"
	"time"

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
	serverError bool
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
	if b.serverError {
		return gql.Response{
			Data:   map[string]any{"claimDropRewards": nil},
			Errors: []gql.ResponseError{{Message: "server error", Path: []any{"claimDropRewards"}}},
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
