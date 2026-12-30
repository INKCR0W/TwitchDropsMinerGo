package inventory

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"

	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/i18n"
)

// combineCampaigns 查询活动详情，与库存和列表合并，返回查全的活动和没查全的活动 ID
func (r *Refresher) combineCampaigns(ctx context.Context, userID int64, started startedCampaigns, listed map[string]campaignPart) (map[string]any, []string, error) {
	var listedIDs, startedIDs []string
	for _, id := range slices.Sorted(maps.Keys(listed)) {
		if listed[id].mayBeApplicable() {
			listedIDs = append(listedIDs, id)
		}
	}
	for id, part := range started.parts {
		if len(part.missing) > 0 && !slices.Contains(listedIDs, id) {
			startedIDs = append(startedIDs, id)
		}
	}
	details, err := r.fetchCampaignDetails(ctx, userID, listedIDs, startedIDs)
	if err != nil {
		return nil, nil, err
	}

	ids := slices.AppendSeq(listedIDs, maps.Keys(started.parts))
	slices.Sort(ids)
	ids = slices.Compact(ids)
	campaigns := make(map[string]any, len(ids))
	var incomplete, names []string
	var cause error
	for _, id := range ids {
		startedPart, isStarted := started.parts[id]
		merged, complete, err := mergeCampaign(startedPart, listed[id], details[id])
		if err != nil {
			return nil, nil, i18n.Error("inventory.merge_campaigns_failed", "error", err)
		}
		switch {
		case !complete, slices.Contains(startedPart.missing, progressField), !started.complete && !startedPart.hasProgress():
			incomplete = append(incomplete, id)
			names = append(names, cmp.Or(stringValue(merged, "name"), id))
			cause = cmp.Or(cause, details[id].err, startedPart.err, listed[id].err)
		case isStarted, isApplicableStatus(stringValue(merged, "status")):
			campaigns[id] = merged
		}
	}
	if len(incomplete) > 0 || !started.complete {
		r.logger.Warn("inventory.campaigns_incomplete", "campaigns", names, "inventory_complete", started.complete, "error", cause)
	}
	return campaigns, incomplete, nil
}

// fetchCampaignDetails 查询活动详情，列表中的活动一个都没有查到时返回错误
func (r *Refresher) fetchCampaignDetails(ctx context.Context, userID int64, listedIDs, startedIDs []string) (map[string]campaignPart, error) {
	ids := slices.Concat(listedIDs, startedIDs)
	results, err := r.requestCampaignDetails(ctx, userID, ids)
	if err != nil {
		return nil, i18n.Error("inventory.request_campaign_details_failed", "error", err)
	}

	details := make(map[string]campaignPart, len(ids))
	for index, id := range ids {
		user, _ := nestedValue(results[index].Response.Data, "user")
		detail := optionalMap(optionalMap(user)["dropCampaign"])
		if stringValue(detail, "id") != id || gql.IsMissing(results[index].Err, "user.dropCampaign") {
			detail = nil
		}
		details[id] = newCampaignPart(detail, "user.dropCampaign", results[index].Err)
	}
	if len(listedIDs) > 0 && !slices.ContainsFunc(listedIDs, func(id string) bool { return details[id].data != nil }) {
		return nil, i18n.Error("inventory.no_campaign_details", "count", len(listedIDs), "error", details[listedIDs[0]].err)
	}
	return details, nil
}

// requestCampaignDetails 分批并发请求，返回的结果与 ids 一一对应
func (r *Refresher) requestCampaignDetails(ctx context.Context, userID int64, ids []string) ([]gql.BatchResult, error) {
	operations := make([]gql.Operation, 0, len(ids))
	for _, id := range ids {
		operation, err := gql.MustLookup(gql.OperationCampaignDetails).WithVariables(map[string]any{
			"channelLogin": strconv.FormatInt(userID, 10),
			"dropID":       id,
		})
		if err != nil {
			return nil, i18n.Error("inventory.build_request_failed", "error", err)
		}
		operations = append(operations, operation)
	}

	queryCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	results := make([]gql.BatchResult, len(operations))
	var wait sync.WaitGroup
	for start := 0; start < len(operations); start += r.chunkSize {
		end := min(start+r.chunkSize, len(operations))
		wait.Go(func() {
			chunk, err := r.gqlClient.DoBatch(queryCtx, operations[start:end])
			if err != nil {
				cancel(err)
				return
			}
			copy(results[start:end], chunk)
		})
	}
	wait.Wait()

	// 调用方取消时的原因不一定满足 errors.Is(err, context.Canceled)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return results, context.Cause(queryCtx)
}
