package watch

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"twitchdropsminergo/internal/gql"
)

func (t *Tracker) SyncChannel(ctx context.Context, channelID int64) (bool, error) {
	if t == nil {
		return false, fmt.Errorf("watch 跟踪器未初始化")
	}

	spec, err := t.lookupChannel(channelID)
	if err != nil {
		return false, err
	}

	fetched, err := t.fetchChannel(ctx, spec)
	if err != nil {
		return false, err
	}

	t.update(spec.ID, func(tracked *trackedChannel) { tracked.apply(spec.StartedAt, fetched) })
	return fetched.Stream != nil, nil
}

func (t *Tracker) SyncChannels(ctx context.Context, channelIDs ...int64) error {
	if t == nil {
		return fmt.Errorf("watch 跟踪器未初始化")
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
				return fmt.Errorf("构造 GetStreamInfo 请求失败: %w", err)
			}
			operations = append(operations, operation)
		}

		results, err := t.gqlClient.DoBatch(ctx, operations)
		if err != nil {
			return fmt.Errorf("批量请求 GetStreamInfo 失败: %w", err)
		}
		if len(results) != len(operations) {
			return fmt.Errorf("GetStreamInfo batch 响应数量不匹配: 请求 %d 个，响应 %d 个", len(operations), len(results))
		}

		pendingDrops := make([]channelSpec, 0, len(chunk))
		for index, result := range results {
			spec := chunk[index]
			if result.Err != nil {
				failures[spec.ID] = result.Err
				continue
			}
			channel, err := parseGetStreamInfoResponse(spec, result.Response)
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
		return fmt.Errorf("%d 个频道的直播信息都没有查到: %w", len(specs), failures[specs[0].ID])
	}

	for _, spec := range specs {
		if err := failures[spec.ID]; err != nil {
			t.logger.Warn("没有查到直播信息，保留频道原状态，稍后再查", "channel_id", spec.ID, "login", spec.Login, "error", err)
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
				t.logger.Log(ctx, failureLevel, "检查频道上线失败，将继续重试", "channel_id", spec.ID, "login", spec.Login, "retry_in", t.onlineDelay.String(), "error", err)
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
