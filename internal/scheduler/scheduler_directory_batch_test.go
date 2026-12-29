package scheduler

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
)

const maxDirectoriesPerRequest = 10

// manyGamesBackend 有 count 个目标游戏，每个游戏有一个同 ID 的频道在播，编号小的优先
func manyGamesBackend(count int) *channelBackend {
	games := make([]domain.Game, 0, count)
	channels := make(map[int64]liveChannel, count)
	for id := range int64(count) {
		game := domain.Game{ID: id + 1, Name: fmt.Sprintf("Game %d", id+1)}
		games = append(games, game)
		channels[game.ID] = liveChannel{game: game, viewers: 100}
	}
	return &channelBackend{campaigns: campaignsFor(games...), channels: channels}
}

func TestDirectoriesAreQueriedInBatches(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const gameCount = maxDirectoriesPerRequest + 2
		backend := manyGamesBackend(gameCount)
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(2 * directoryQueryDuration)
		assertWatching(t, scheduler, 1)
		if channels := scheduler.StatusSnapshot().Channels; len(channels) != gameCount {
			t.Fatalf("两批目录都应查到: got=%d want=%d", len(channels), gameCount)
		}
		if backend.largestDirectoryBatch > maxDirectoriesPerRequest {
			t.Fatalf("一次请求查了 %d 个目录", backend.largestDirectoryBatch)
		}
	})
}

func TestDirectoryTimeoutDelaysSwitchOnlyOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const refreshAt = DefaultMaintenanceReload
		backend := manyGamesBackend(2*maxDirectoriesPerRequest + 5)
		backend.directoryHangs = outage{from: refreshAt, to: refreshAt + time.Hour}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(refreshAt + time.Second)
		backend.update(1, func(channel *liveChannel) { channel.offline = true })
		backend.pubsub.push(t, "video-playback-by-id.1", `{"type":"stream-down"}`)

		advanceClock(requestTimeout)
		assertWatching(t, scheduler, 2)
		if count := strings.Count(scheduler.StatusSnapshot().LastError, errOutage.Error()); count != 1 {
			t.Fatalf("整批失败应只说明一次，实际 %d 次: %q", count, scheduler.StatusSnapshot().LastError)
		}
	})
}

func TestFailedDirectoryBatchKeepsEarlierResults(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const gameCount = maxDirectoriesPerRequest + 2
		backend := manyGamesBackend(gameCount)
		backend.directoryHangs = outage{from: time.Second, to: time.Minute}
		scheduler := startScheduler(t, backend.newScheduler(t))

		const failedAt = directoryQueryDuration + requestTimeout
		advanceClock(failedAt)
		assertWatching(t, scheduler, 1)
		if status := scheduler.StatusSnapshot(); len(status.Channels) != maxDirectoriesPerRequest || status.LastError == "" {
			t.Fatalf("应保留第一批的频道并记录失败: channels=%d LastError=%q", len(status.Channels), status.LastError)
		}

		advanceClock(DefaultErrorRetryDelay + 2*directoryQueryDuration)
		if status := scheduler.StatusSnapshot(); len(status.Channels) != gameCount || status.LastError != "" {
			t.Fatalf("重试成功后应补齐频道: channels=%d LastError=%q", len(status.Channels), status.LastError)
		}
	})
}

func TestDirectoriesAreQueriedWhenRestrictedChannelsFail(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &channelBackend{
			campaigns: func(startedAt time.Time) []domain.CampaignSpec {
				return append(campaignsFor(apex)(startedAt), restrictedCampaign(startedAt, 72*time.Hour, 1))
			},
			channels:    map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: apex, viewers: 500}},
			batchOutage: outage{to: time.Hour},
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(batchQueryDuration + directoryQueryDuration)
		assertWatching(t, scheduler, 2)
		if lastError := scheduler.StatusSnapshot().LastError; !strings.Contains(lastError, errOutage.Error()) {
			t.Fatalf("应记录限定频道查询失败: %q", lastError)
		}
	})
}

func TestDirectoriesOfPreferredGamesAreQueriedFirst(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := manyGamesBackend(maxDirectoriesPerRequest + 2)
		inPriorityOrder := backend.campaigns
		backend.campaigns = func(startedAt time.Time) []domain.CampaignSpec {
			campaigns := inPriorityOrder(startedAt)
			slices.Reverse(campaigns)
			return campaigns
		}
		backend.directoryHangs = outage{from: time.Second, to: time.Hour}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(directoryQueryDuration + requestTimeout)
		assertWatching(t, scheduler, 1)
	})
}

func TestSilentlyOfflineChannelIsLeftDuringDirectoryOutage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &channelBackend{
			campaigns:       campaignsFor(rust, apex),
			channels:        map[int64]liveChannel{1: {game: rust, viewers: 900}, 2: {game: rust, viewers: 500}},
			directoryOutage: map[string]outage{"apex": {to: 3 * time.Hour}},
		}
		scheduler := startScheduler(t, backend.newScheduler(t))

		advanceClock(time.Minute)
		assertWatching(t, scheduler, 1)
		backend.update(1, func(channel *liveChannel) { channel.offline = true })
		advanceClock(2 * DefaultErrorRetryDelay)
		assertWatching(t, scheduler, 2)
	})
}
