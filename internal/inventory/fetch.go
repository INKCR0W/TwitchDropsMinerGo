package inventory

import (
	"context"
	"fmt"
	"slices"
	"time"

	"twitchdropsminergo/internal/gql"
)

// campaignEnvelope 是活动列表中的一个条目，Missing 为其中没有查到、要由详情补上的字段
type campaignEnvelope struct {
	ID      string
	Data    map[string]any
	Missing []string
}

func (r *Refresher) fetchInventoryPayload(ctx context.Context) (map[string]any, map[string]time.Time, error) {
	response, err := r.gqlClient.Do(ctx, gql.MustLookup(gql.OperationInventory))
	// 进度和领取状态没有别处可补，缺失时可能把领过的掉宝当成没领
	if gql.IsIncomplete(err, "currentUser.inventory.dropCampaignsInProgress", "currentUser.inventory.gameEventDrops") {
		return nil, nil, fmt.Errorf("请求 Inventory 失败: %w", err)
	}
	if err != nil {
		r.logger.Warn("Inventory 响应中有部分内容没查到，使用其余数据", "error", err)
	}

	inventoryRoot, err := nestedValue(response.Data, "currentUser", "inventory")
	if err != nil {
		return nil, nil, fmt.Errorf("解析 Inventory 响应失败: %w", err)
	}

	inventoryMap, err := asMap(inventoryRoot, "Inventory.currentUser.inventory")
	if err != nil {
		return nil, nil, err
	}

	ongoingCampaigns, err := sliceFromMap(inventoryMap, "dropCampaignsInProgress")
	if err != nil {
		return nil, nil, err
	}
	inventoryPayload, err := campaignsByID(ongoingCampaigns)
	if err != nil {
		return nil, nil, err
	}

	gameEventDrops, err := sliceFromMap(inventoryMap, "gameEventDrops")
	if err != nil {
		return nil, nil, err
	}
	claimedBenefits, err := parseClaimedBenefits(gameEventDrops)
	if err != nil {
		return nil, nil, err
	}

	return inventoryPayload, claimedBenefits, nil
}

func (r *Refresher) fetchAvailableCampaigns(ctx context.Context) ([]campaignEnvelope, error) {
	response, queryErr := r.gqlClient.Do(ctx, gql.MustLookup(gql.OperationCampaigns))
	if gql.IsMissing(queryErr, "currentUser.dropCampaigns") {
		return nil, fmt.Errorf("请求 Campaigns 失败: %w", queryErr)
	}

	campaignsRoot, err := nestedValue(response.Data, "currentUser", "dropCampaigns")
	if err != nil {
		return nil, fmt.Errorf("解析 Campaigns 响应失败: %w", err)
	}

	var campaignList []any
	if campaignsRoot != nil {
		if campaignList, err = asSlice(campaignsRoot, "Campaigns.currentUser.dropCampaigns"); err != nil {
			return nil, err
		}
	}

	if queryErr != nil {
		if len(campaignList) > 0 && !slices.ContainsFunc(campaignList, func(item any) bool { return item != nil }) {
			return nil, fmt.Errorf("活动列表的 %d 个条目都没有查到: %w", len(campaignList), queryErr)
		}
		r.logger.Warn("Campaigns 响应中有部分内容没查到，使用其余数据", "error", queryErr)
	}

	availableCampaigns := make([]campaignEnvelope, 0, len(campaignList))
	for index, item := range campaignList {
		if item == nil {
			continue
		}
		campaignData, err := asMap(item, fmt.Sprintf("Campaigns.currentUser.dropCampaigns[%d]", index))
		if err != nil {
			return nil, err
		}
		var missing []string
		for _, field := range listedCampaignFields {
			if gql.IsIncomplete(queryErr, fmt.Sprintf("currentUser.dropCampaigns.%d.%s", index, field)) {
				missing = append(missing, field)
			}
		}
		if !isApplicableStatus(stringValue(campaignData, "status")) && !slices.Contains(missing, "status") {
			continue
		}

		campaignID := stringValue(campaignData, "id")
		if campaignID == "" {
			return nil, fmt.Errorf("Campaigns.currentUser.dropCampaigns[%d].id 不能为空", index)
		}

		availableCampaigns = append(availableCampaigns, campaignEnvelope{
			ID:      campaignID,
			Data:    cloneMap(campaignData),
			Missing: missing,
		})
	}

	return availableCampaigns, nil
}

func (r *Refresher) fetchRewardCampaigns(ctx context.Context) ([]map[string]any, error) {
	response, err := r.gqlClient.Do(ctx, gql.MustLookup(gql.OperationRewardCampaigns))
	required := make([]string, 0, 2*len(rewardCampaignKeys))
	for _, key := range rewardCampaignKeys {
		required = append(required, key, "currentUser."+key)
	}
	if gql.IsIncomplete(err, required...) {
		return nil, fmt.Errorf("请求 RewardCampaigns 失败: %w", err)
	}
	if err != nil {
		r.logger.Warn("RewardCampaigns 响应中有部分内容没查到，使用其余数据", "error", err)
	}

	data, err := asMap(response.Data, "RewardCampaigns.data")
	if err != nil {
		return nil, fmt.Errorf("解析 RewardCampaigns 响应失败: %w", err)
	}

	campaigns, err := collectRewardCampaigns(data)
	if err != nil {
		return nil, err
	}
	userCampaigns, err := collectRewardCampaigns(optionalMap(data["currentUser"]))
	if err != nil {
		return nil, err
	}
	return append(campaigns, userCampaigns...), nil
}

func campaignsByID(values []any) (map[string]any, error) {
	campaigns := make(map[string]any, len(values))
	for index, item := range values {
		campaignData, err := asMap(item, fmt.Sprintf("campaigns[%d]", index))
		if err != nil {
			return nil, err
		}

		campaignID := stringValue(campaignData, "id")
		if campaignID == "" {
			return nil, fmt.Errorf("campaigns[%d].id 不能为空", index)
		}
		campaigns[campaignID] = cloneMap(campaignData)
	}

	return campaigns, nil
}
