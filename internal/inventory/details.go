package inventory

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"

	"twitchdropsminergo/internal/gql"
)

// buildCampaign 读取的活动字段，detailOnlyFields 不能指望由活动列表提供
var (
	listedCampaignFields = []string{"name", "game", "self", "accountLinkURL", "startAt", "endAt", "status"}
	detailOnlyFields     = []string{"allow", "timeBasedDrops", "game.slug"}
)

// fetchCampaignDetails 查询各活动的详情并与列表和库存数据合并，个别活动没查到时使用已有的数据，全部没查到时返回错误
func (r *Refresher) fetchCampaignDetails(ctx context.Context, userID int64, inventoryPayload map[string]any, availableCampaigns []campaignEnvelope) (map[string]any, error) {
	results, err := r.requestCampaignDetails(ctx, userID, availableCampaigns)
	if err != nil {
		return nil, fmt.Errorf("请求 CampaignDetails 失败: %w", err)
	}

	details := make([]map[string]any, len(results))
	failures := make([]error, len(results))
	for index, result := range results {
		campaign := availableCampaigns[index]
		details[index], failures[index] = parseCampaignDetail(campaign, result)
		if failures[index] == nil && result.Err != nil {
			r.logger.Debug("活动详情没有查全，缺少的字段列表里已有或用不到", "campaign_id", campaign.ID, "error", result.Err)
		}
	}
	if len(results) > 0 && !slices.Contains(failures, nil) {
		return nil, fmt.Errorf("%d 个活动的详情都没有查到: %w", len(results), failures[0])
	}

	complete := make(map[string]map[string]any, len(availableCampaigns))
	campaigns := make(map[string]any, len(availableCampaigns))
	for index, campaign := range availableCampaigns {
		detail := details[index]
		if err := failures[index]; err != nil {
			logger := r.logger.With("campaign_id", campaign.ID, "campaign", stringValue(campaign.Data, "name"), "error", err)
			previous, known := r.knownCampaigns[campaign.ID]
			_, started := inventoryPayload[campaign.ID]
			switch {
			case known:
				logger.Warn("没有查到活动详情，沿用上次的数据")
				detail = previous
			case started:
				logger.Warn("没有查到活动详情，使用库存中的数据")
				campaigns[campaign.ID] = campaign.Data
				continue
			default:
				logger.Warn("没有查到活动详情，跳过该活动")
				continue
			}
		}

		merged, err := mergeMaps(campaign.Data, detail)
		if err != nil {
			return nil, fmt.Errorf("合并 Campaigns 与 CampaignDetails 数据失败: %w", err)
		}
		complete[campaign.ID] = merged
		// 列表没有查到状态的活动，到这里才知道是否已经结束
		if isApplicableStatus(stringValue(merged, "status")) {
			campaigns[campaign.ID] = merged
		}
	}
	r.knownCampaigns = complete

	return mergeMaps(inventoryPayload, campaigns)
}

// requestCampaignDetails 分批并发请求，返回的结果与 campaigns 一一对应
func (r *Refresher) requestCampaignDetails(ctx context.Context, userID int64, campaigns []campaignEnvelope) ([]gql.BatchResult, error) {
	operations := make([]gql.Operation, 0, len(campaigns))
	for _, campaign := range campaigns {
		operation, err := gql.MustLookup(gql.OperationCampaignDetails).WithVariables(map[string]any{
			"channelLogin": strconv.FormatInt(userID, 10),
			"dropID":       campaign.ID,
		})
		if err != nil {
			return nil, fmt.Errorf("构造请求失败: %w", err)
		}
		operations = append(operations, operation)
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	results := make([]gql.BatchResult, len(operations))
	var wait sync.WaitGroup
	for start := 0; start < len(operations); start += r.chunkSize {
		end := min(start+r.chunkSize, len(operations))
		wait.Go(func() {
			chunk, err := r.gqlClient.DoBatch(ctx, operations[start:end])
			if err != nil {
				cancel(err)
				return
			}
			copy(results[start:end], chunk)
		})
	}
	wait.Wait()

	return results, context.Cause(ctx)
}

func parseCampaignDetail(campaign campaignEnvelope, result gql.BatchResult) (map[string]any, error) {
	for _, field := range slices.Concat(campaign.Missing, detailOnlyFields) {
		if gql.IsIncomplete(result.Err, "user.dropCampaign."+field) {
			return nil, result.Err
		}
	}

	value, err := nestedValue(result.Response.Data, "user", "dropCampaign")
	if err != nil {
		return nil, fmt.Errorf("解析 CampaignDetails 响应失败: %w", err)
	}
	detail, err := asMap(value, "CampaignDetails.user.dropCampaign")
	if err != nil {
		return nil, err
	}
	if id := stringValue(detail, "id"); id != campaign.ID {
		return nil, fmt.Errorf("CampaignDetails 返回了其他活动: %q", id)
	}
	for _, field := range campaign.Missing {
		if isNilValue(detail[field]) {
			return nil, fmt.Errorf("活动列表和详情都没有 %s", field)
		}
	}
	return detail, nil
}
