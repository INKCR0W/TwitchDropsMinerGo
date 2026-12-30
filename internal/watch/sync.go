package watch

import (
	"context"
	"log/slog"
	"time"

	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/i18n"
)

func (t *Tracker) SyncChannels(ctx context.Context, channelIDs ...int64) error {
	if t == nil {
		return i18n.Error("watch.tracker_not_initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	specs, err := t.collectChannels(channelIDs)
	if err != nil {
		return err
	}
	if len(specs) == 0 {
		return nil
	}

	fetched := make(map[int64]fetchedChannel, len(specs))
	failures := make(map[int64]error)
	for _, chunk := range chunkSpecs(specs, t.batchSize) {
		operations := make([]gql.Operation, 0, len(chunk))
		for _, spec := range chunk {
			operation, err := gql.MustLookup(gql.OperationGetStreamInfo).WithVariables(map[string]any{
				"channel": spec.Login,
			})
			if err != nil {
				return i18n.Error("watch.build_stream_info_request_failed", "error", err)
			}
			operations = append(operations, operation)
		}

		results, err := t.gqlClient.DoBatch(ctx, operations)
		if err != nil {
			return i18n.Error("watch.batch_stream_info_failed", "error", err)
		}
		if len(results) != len(operations) {
			return i18n.Error("watch.stream_info_count_mismatch", "requested", len(operations), "received", len(results))
		}

		pendingDrops := make([]channelSpec, 0, len(chunk))
		for index, result := range results {
			spec := chunk[index]
			channel, err := parseGetStreamInfoResponse(spec, result.Response, result.Err)
			if err != nil {
				failures[spec.ID] = err
				continue
			}
			fetched[spec.ID] = channel
			if channel.Stream != nil {
				pendingDrops = append(pendingDrops, spec)
			}
		}

		if len(pendingDrops) > 0 {
			if err := t.fillOfferedCampaigns(ctx, pendingDrops, fetched); err != nil {
				return err
			}
		}
	}

	if len(fetched) == 0 {
		return i18n.Error("watch.no_stream_info", "count", len(specs), "error", failures[specs[0].ID])
	}

	for _, spec := range specs {
		if err := failures[spec.ID]; err != nil {
			t.logger.Warn("watch.stream_info_unavailable", "channel_id", spec.ID, "login", spec.Login, "error", err)
			t.update(spec.ID, func(tracked *trackedChannel) { t.startRecheckLocked(tracked, t.onlineDelay) })
			continue
		}
		t.update(spec.ID, func(tracked *trackedChannel) { tracked.apply(spec.StartedAt, fetched[spec.ID]) })
	}

	return nil
}

// startRecheckLocked 在 delay 之后开始复核，已经在复核时不变
func (t *Tracker) startRecheckLocked(tracked *trackedChannel, delay time.Duration) {
	if tracked.cancelRecheck != nil {
		return
	}
	ctx, cancel := context.WithCancel(t.ctx)
	tracked.cancelRecheck = cancel
	channelID := tracked.channel.ID
	t.wg.Go(func() { t.recheckChannel(ctx, channelID, delay) })
}

// recheckChannel 等 delay 后查询，还不能结束复核时到 settledFrom 再查，查询失败时隔 onlineDelay 重试。
// 等待期间的新事件不推迟这次查询，否则持续有事件时会一直查不了。复核结束、频道下播或移除、跟踪器关闭时 ctx 被取消
func (t *Tracker) recheckChannel(ctx context.Context, channelID int64, delay time.Duration) {
	failureLevel := slog.LevelWarn
	for ctx.Err() == nil && sleepContext(ctx, delay) == nil {
		spec, err := t.lookupChannel(channelID)
		if err != nil {
			return
		}
		fetched, err := t.fetchChannel(ctx, spec)
		if err != nil {
			if ctx.Err() == nil {
				t.logger.Log(ctx, failureLevel, "watch.online_check_failed", "channel_id", spec.ID, "login", spec.Login, "retry_in", t.onlineDelay.String(), "error", err)
			}
			failureLevel = slog.LevelDebug
			delay = t.onlineDelay
			continue
		}
		t.update(channelID, func(tracked *trackedChannel) {
			tracked.apply(spec.StartedAt, fetched)
			delay = time.Until(tracked.settledFrom)
		})
	}
}
