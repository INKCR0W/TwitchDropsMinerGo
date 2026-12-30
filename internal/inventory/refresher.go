package inventory

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/rewards"
)

const defaultChunkSize = 20

type GQLClient interface {
	Do(context.Context, gql.Operation) (gql.Response, error)
	DoBatch(context.Context, []gql.Operation) ([]gql.BatchResult, error)
}

type AuthState interface {
	Validate(context.Context) error
	Snapshot() auth.Snapshot
}

type Options struct {
	GQLClient      GQLClient
	AuthState      AuthState
	RewardProgress map[string]rewards.Progress
	Clock          func() time.Time
	ChunkSize      int
	Logger         *slog.Logger
}

type RefreshOptions struct {
	EnableBadgesEmotes bool
}

type Snapshot struct {
	Inventory           []*domain.DropsCampaign
	Campaigns           map[string]*domain.DropsCampaign
	Drops               map[string]*domain.TimedDrop
	MaintenanceTriggers []time.Time
	// Incomplete 是这次没查全的活动 ID
	Incomplete []string
	// StartedUnknown 表示库存没查全，这次没查到的活动都可能已有进度或已领取
	StartedUnknown bool
}

type Refresher struct {
	gqlClient             GQLClient
	authState             AuthState
	logger                *slog.Logger
	rewardMu              sync.RWMutex
	completedRewardIDs    map[string]struct{}
	rewardProgressMinutes map[string]int
	now                   func() time.Time
	chunkSize             int
	rewardCampaigns       []map[string]any // 最近一次查到的，只在 Refresh 中读写
}

func NewRefresher(options Options) (*Refresher, error) {
	if options.GQLClient == nil {
		return nil, i18n.Error("inventory.gql_client_required")
	}
	if options.AuthState == nil {
		return nil, i18n.Error("inventory.auth_state_required")
	}

	now := options.Clock
	if now == nil {
		now = time.Now
	}

	chunkSize := options.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	completedRewardIDs := rewards.CompletedCampaignIDs(options.RewardProgress)
	rewardProgressMinutes := rewardMinutesByCampaignID(options.RewardProgress)

	return &Refresher{
		gqlClient:             options.GQLClient,
		authState:             options.AuthState,
		logger:                logger,
		completedRewardIDs:    completedRewardIDs,
		rewardProgressMinutes: rewardProgressMinutes,
		now:                   now,
		chunkSize:             chunkSize,
	}, nil
}

func (r *Refresher) UpdateRewardProgress(progress map[string]rewards.Progress) {
	if r == nil {
		return
	}

	r.rewardMu.Lock()
	defer r.rewardMu.Unlock()
	r.completedRewardIDs = rewards.CompletedCampaignIDs(progress)
	r.rewardProgressMinutes = rewardMinutesByCampaignID(progress)
}

func (r *Refresher) rewardProgressState() (map[string]struct{}, map[string]int) {
	r.rewardMu.RLock()
	defer r.rewardMu.RUnlock()
	return cloneStringSet(r.completedRewardIDs), cloneIntMap(r.rewardProgressMinutes)
}

func rewardMinutesByCampaignID(progress map[string]rewards.Progress) map[string]int {
	if len(progress) == 0 {
		return nil
	}

	result := make(map[string]int, len(progress))
	for campaignID, item := range progress {
		if item.MinutesWatched <= 0 {
			continue
		}
		result[campaignID] = item.MinutesWatched
	}
	return result
}

func cloneStringSet(values map[string]struct{}) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}

	cloned := make(map[string]struct{}, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func cloneIntMap(values map[string]int) map[string]int {
	if len(values) == 0 {
		return nil
	}

	cloned := make(map[string]int, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

// Refresh 拉取并合并库存数据，不能并发调用
func (r *Refresher) Refresh(ctx context.Context, options RefreshOptions) (Snapshot, error) {
	if r == nil {
		return Snapshot{}, i18n.Error("inventory.refresher_not_initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if err := r.authState.Validate(ctx); err != nil {
		return Snapshot{}, i18n.Error("inventory.validate_auth_failed", "error", err)
	}

	authSnapshot := r.authState.Snapshot()
	if authSnapshot.UserID == 0 {
		return Snapshot{}, i18n.Error("inventory.user_id_missing")
	}
	now := r.now().UTC()

	started, err := r.fetchStartedCampaigns(ctx)
	if err != nil {
		return Snapshot{}, err
	}

	listed, err := r.fetchListedCampaigns(ctx)
	if err != nil {
		return Snapshot{}, err
	}

	mergedPayload, incomplete, err := r.combineCampaigns(ctx, authSnapshot.UserID, started, listed)
	if err != nil {
		return Snapshot{}, err
	}

	rewardCampaigns, err := r.fetchRewardCampaigns(ctx)
	if ctx.Err() != nil {
		return Snapshot{}, ctx.Err()
	}
	if err != nil {
		r.logger.Warn("inventory.reward_campaigns_incomplete", "found_count", len(rewardCampaigns), "known_count", len(r.rewardCampaigns), "error", err)
		rewardCampaigns = addKnownRewardCampaigns(rewardCampaigns, r.rewardCampaigns)
	}
	r.rewardCampaigns = rewardCampaigns
	mergedPayload, err = mergeMaps(mergedPayload, r.convertRewardCampaigns(r.rewardCampaigns, now))
	if err != nil {
		return Snapshot{}, i18n.Error("inventory.merge_reward_campaigns_failed", "error", err)
	}

	campaigns, err := buildCampaigns(mergedPayload, started.claimedBenefits, r.logger)
	if err != nil {
		return Snapshot{}, err
	}

	snapshot := buildSnapshot(campaigns, now, options)
	snapshot.Incomplete, snapshot.StartedUnknown = incomplete, !started.complete
	return snapshot, nil
}
