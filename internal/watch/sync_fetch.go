package watch

import (
	"context"
	"strconv"

	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/i18n"
)

func (t *Tracker) lookupChannel(channelID int64) (channelSpec, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	tracked, ok := t.channels[channelID]
	if !ok || tracked == nil || tracked.channel == nil {
		return channelSpec{}, ErrChannelNotTracked
	}

	return tracked.startQuery(), nil
}

func (t *Tracker) collectChannels(channelIDs []int64) ([]channelSpec, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	specs := make([]channelSpec, 0, len(channelIDs))
	for _, channelID := range channelIDs {
		tracked, ok := t.channels[channelID]
		if !ok || tracked == nil || tracked.channel == nil {
			return nil, ErrChannelNotTracked
		}
		specs = append(specs, tracked.startQuery())
	}
	return specs, nil
}

func (t *Tracker) fetchChannel(ctx context.Context, spec channelSpec) (fetchedChannel, error) {
	operation, err := gql.MustLookup(gql.OperationGetStreamInfo).WithVariables(map[string]any{
		"channel": spec.Login,
	})
	if err != nil {
		return fetchedChannel{}, i18n.Error("watch.build_stream_info_request_failed", "error", err)
	}

	response, err := t.gqlClient.Do(ctx, operation)
	fetched, err := parseGetStreamInfoResponse(spec, response, err)
	if err != nil {
		return fetchedChannel{}, i18n.Error("watch.query_stream_info_failed", "error", err)
	}

	if fetched.Stream == nil {
		return fetched, nil
	}

	available, err := gql.MustLookup(gql.OperationAvailableDrops).WithVariables(map[string]any{
		"channelID": strconv.FormatInt(spec.ID, 10),
	})
	if err != nil {
		return fetchedChannel{}, i18n.Error("watch.build_available_drops_request_failed", "error", err)
	}

	response, err = t.gqlClient.Do(ctx, available)
	if ctx.Err() != nil {
		return fetchedChannel{}, i18n.Error("watch.request_available_drops_failed", "error", ctx.Err())
	}
	fetched.Stream.OfferedCampaignIDs, err = parseAvailableDropsResponse(response, err)
	if err != nil {
		// 保留已确认的在线 stream, 不能因为查不到可推进活动就把频道判为离线
		t.logger.Warn("watch.available_campaigns_unavailable", "channel_id", spec.ID, "error", err)
	}
	return fetched, nil
}

func (t *Tracker) fillOfferedCampaigns(ctx context.Context, specs []channelSpec, fetched map[int64]fetchedChannel) error {
	operations := make([]gql.Operation, 0, len(specs))
	for _, spec := range specs {
		operation, err := gql.MustLookup(gql.OperationAvailableDrops).WithVariables(map[string]any{
			"channelID": strconv.FormatInt(spec.ID, 10),
		})
		if err != nil {
			return i18n.Error("watch.build_available_drops_request_failed", "error", err)
		}
		operations = append(operations, operation)
	}

	results, err := t.gqlClient.DoBatch(ctx, operations)
	if err != nil {
		t.logger.Warn("watch.batch_available_drops_failed", "channel_count", len(specs), "error", err)
		return nil
	}
	if len(results) != len(operations) {
		t.logger.Warn("watch.available_drops_count_mismatch", "requested", len(operations), "received", len(results))
		return nil
	}

	var failures []error
	for index, result := range results {
		spec := specs[index]
		campaignIDs, err := parseAvailableDropsResponse(result.Response, result.Err)
		if err != nil {
			failures = append(failures, i18n.Error("watch.channel_error", "channel_id", spec.ID, "error", err))
			continue
		}

		channel := fetched[spec.ID]
		if channel.Stream == nil {
			continue
		}
		channel.Stream.OfferedCampaignIDs = campaignIDs
		fetched[spec.ID] = channel
	}
	if len(failures) > 0 {
		t.logger.Warn("watch.some_available_campaigns_unavailable", "channel_count", len(failures), "first_error", failures[0])
	}

	return nil
}
