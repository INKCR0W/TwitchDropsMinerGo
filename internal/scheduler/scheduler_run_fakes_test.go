package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/inventory"
)

const (
	popularChannelID = 11
	backupChannelID  = 12
)

var errOutage = errors.New("service unavailable")

// outage 是一段故障时间，用启动后经过的时长表示，不含终点
type outage struct {
	from, to time.Duration
}

func (o outage) activeAt(elapsed time.Duration) bool {
	return o.from <= elapsed && elapsed < o.to
}

// logHook 在第一次写出指定日志时执行回调，用来在调度步骤执行途中插入事件
type logHook struct {
	slog.Handler
	message string
	run     func()
}

func (h *logHook) Handle(ctx context.Context, record slog.Record) error {
	if run := h.run; run != nil && record.Message == h.message {
		h.run = nil
		run()
	}
	return h.Handler.Handle(ctx, record)
}

// pipelineBackend 模拟 Twitch 的库存、频道目录、观看进度和认领接口，请求时刻用启动后经过的时长表示
type pipelineBackend struct {
	refreshDelay    time.Duration
	refreshOutage   outage
	directoryDelay  time.Duration
	directoryOutage outage
	triggers        []time.Duration
	claimableDrops  int
	claimableFrom   time.Duration
	claimDelay      time.Duration
	progressFrozen  bool
	logger          *slog.Logger

	startedAt time.Time
	tracker   *fakeTracker

	mu               sync.Mutex
	offlineChannelID int64
	refreshes        []time.Duration
	directoryQueries []time.Duration
	claims           []time.Duration
	heartbeats       map[int64][]time.Duration
}

func (b *pipelineBackend) start(t *testing.T) *Scheduler {
	t.Helper()
	b.startedAt = time.Now()
	b.heartbeats = make(map[int64][]time.Duration)
	b.tracker = newFakeTracker()
	b.tracker.sendWatchFunc = func(_ context.Context, channelID int64) (bool, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.heartbeats[channelID] = append(b.heartbeats[channelID], b.elapsed())
		return true, nil
	}
	return startScheduler(t, newTestScheduler(t, testSchedulerOptions{
		logger:    b.logger,
		refresher: b,
		gqlClient: b,
		tracker:   b.tracker,
		now:       time.Now,
	}))
}

func (b *pipelineBackend) elapsed() time.Duration {
	return time.Since(b.startedAt)
}

func (b *pipelineBackend) takeOffline(channelID int64) {
	b.mu.Lock()
	b.offlineChannelID = channelID
	b.mu.Unlock()
	b.tracker.applyChannel(domain.Channel{ID: channelID, Login: strconv.FormatInt(channelID, 10)})
}

func (b *pipelineBackend) bringOnline(channelID int64) {
	b.tracker.applyChannel(domain.Channel{
		ID:     channelID,
		Login:  strconv.FormatInt(channelID, 10),
		Stream: &domain.Stream{BroadcastID: channelID, Game: &domain.Game{ID: 1, Name: "Rust"}, DropsEnabled: true},
	})
}

func (b *pipelineBackend) heartbeatsSince(channelID int64, since time.Duration) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := 0
	for _, sentAt := range b.heartbeats[channelID] {
		if sentAt >= since {
			count++
		}
	}
	return count
}

func (b *pipelineBackend) requestTimes(requests *[]time.Duration) []time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]time.Duration(nil), *requests...)
}

func (b *pipelineBackend) record(requests *[]time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	*requests = append(*requests, b.elapsed())
}

func (b *pipelineBackend) Refresh(ctx context.Context, _ inventory.RefreshOptions) (inventory.Snapshot, error) {
	b.record(&b.refreshes)
	failing := b.refreshOutage.activeAt(b.elapsed())
	if err := sleepContext(ctx, b.refreshDelay); err != nil {
		return inventory.Snapshot{}, err
	}
	if failing {
		return inventory.Snapshot{}, errOutage
	}

	endsAt := b.startedAt.Add(72 * time.Hour)
	specs := []domain.CampaignSpec{campaignSpecWithDrop("campaign-watch", domain.Game{ID: 1, Name: "Rust"}, b.startedAt.Add(-time.Hour), endsAt, nil,
		domain.TimedDropSpec{RequiredMinutes: 1440, RealCurrentMinutes: b.watchedMinutes()})}
	if b.elapsed() >= b.claimableFrom {
		for index := range b.claimableDrops {
			id := fmt.Sprintf("campaign-claim-%d", index)
			specs = append(specs, campaignSpecWithDrop(id, domain.Game{ID: 2, Name: "Apex"}, b.startedAt.Add(-time.Hour), endsAt, nil,
				domain.TimedDropSpec{RequiredMinutes: 30, RealCurrentMinutes: 30, ClaimID: id}))
		}
	}

	campaigns := make([]*domain.DropsCampaign, 0, len(specs))
	for _, spec := range specs {
		campaign, err := domain.NewCampaign(spec)
		if err != nil {
			return inventory.Snapshot{}, err
		}
		campaigns = append(campaigns, campaign)
	}
	snapshot := snapshotFromCampaigns(campaigns...)
	for _, trigger := range b.triggers {
		snapshot.MaintenanceTriggers = append(snapshot.MaintenanceTriggers, b.startedAt.Add(trigger))
	}
	return snapshot, nil
}

func (b *pipelineBackend) watchedMinutes() int {
	if b.progressFrozen {
		return 0
	}
	return int(b.elapsed().Minutes())
}

func (b *pipelineBackend) Do(ctx context.Context, operation gql.Operation) (gql.Response, error) {
	switch operation.OperationName {
	case "DirectoryPage_Game":
		return b.listChannels(ctx)
	case "DropCurrentSessionContext":
		return gql.Response{Data: map[string]any{"currentUser": map[string]any{"dropCurrentSession": map[string]any{
			"dropID":                "campaign-watch-drop",
			"currentMinutesWatched": float64(b.watchedMinutes()),
		}}}}, nil
	case "DropsPage_ClaimDropRewards":
		b.record(&b.claims)
		if err := sleepContext(ctx, b.claimDelay); err != nil {
			return gql.Response{}, err
		}
		return gql.Response{Data: map[string]any{"claimDropRewards": map[string]any{"status": "ELIGIBLE_FOR_ALL"}}}, nil
	default:
		return gql.Response{}, nil
	}
}

func (b *pipelineBackend) listChannels(ctx context.Context) (gql.Response, error) {
	b.record(&b.directoryQueries)
	failing := b.directoryOutage.activeAt(b.elapsed())
	if err := sleepContext(ctx, b.directoryDelay); err != nil {
		return gql.Response{}, err
	}
	if failing {
		return gql.Response{}, errOutage
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	edges := make([]any, 0, 2)
	for viewers, channelID := range map[int]int64{900: popularChannelID, 500: backupChannelID} {
		if channelID == b.offlineChannelID {
			continue
		}
		id := strconv.FormatInt(channelID, 10)
		edges = append(edges, map[string]any{"node": map[string]any{
			"id":           id,
			"viewersCount": viewers,
			"game":         map[string]any{"id": "1", "displayName": "Rust"},
			"broadcaster":  map[string]any{"id": id, "login": id, "displayName": id},
		}})
	}
	return gql.Response{Data: map[string]any{"game": map[string]any{"streams": map[string]any{"edges": edges}}}}, nil
}
