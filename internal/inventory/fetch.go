package inventory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"twitchdropsminergo/internal/gql"
)

// startedCampaigns 是库存中进行中的活动和已领奖励。complete 为 false 时有条目没查到，不在 parts 中的活动可能已有进度或已领取
type startedCampaigns struct {
	parts           map[string]campaignPart
	claimedBenefits map[string]time.Time
	complete        bool
}

func (r *Refresher) fetchStartedCampaigns(ctx context.Context) (startedCampaigns, error) {
	const startedPath = "currentUser.inventory.dropCampaignsInProgress"
	response, queryErr := r.gqlClient.Do(ctx, gql.MustLookup(gql.OperationInventory))
	if gql.IsMissing(queryErr, startedPath) {
		return startedCampaigns{}, fmt.Errorf("请求 Inventory 失败: %w", queryErr)
	}

	inventoryRoot, err := nestedValue(response.Data, "currentUser", "inventory")
	if err != nil {
		return startedCampaigns{}, fmt.Errorf("解析 Inventory 响应失败: %w", err)
	}
	inventoryMap, err := asMap(inventoryRoot, "Inventory.currentUser.inventory")
	if err != nil {
		return startedCampaigns{}, err
	}
	campaignList, err := sliceFromMap(inventoryMap, "dropCampaignsInProgress")
	if err != nil {
		return startedCampaigns{}, err
	}
	benefitList, err := sliceFromMap(inventoryMap, "gameEventDrops")
	if err != nil {
		return startedCampaigns{}, err
	}

	hasUnknown := slices.ContainsFunc(campaignList, func(item any) bool { return stringValue(optionalMap(item), "id") == "" })
	claimedBenefits, benefitsComplete := parseClaimedBenefits(benefitList)
	return startedCampaigns{
		parts:           parseCampaignParts(campaignList, startedPath, queryErr),
		claimedBenefits: claimedBenefits,
		complete:        !hasUnknown && benefitsComplete && !gql.IsMissing(queryErr, "currentUser.inventory.gameEventDrops"),
	}, nil
}

func (r *Refresher) fetchListedCampaigns(ctx context.Context) (map[string]campaignPart, error) {
	const listPath = "currentUser.dropCampaigns"
	response, queryErr := r.gqlClient.Do(ctx, gql.MustLookup(gql.OperationCampaigns))
	if gql.IsMissing(queryErr, listPath) {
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

	parts := parseCampaignParts(campaignList, listPath, queryErr)
	if queryErr != nil && len(campaignList) > 0 && len(parts) == 0 {
		return nil, fmt.Errorf("活动列表的 %d 个条目都没有查到: %w", len(campaignList), queryErr)
	}
	return parts, nil
}

// fetchRewardCampaigns 返回查全的奖励活动，有没查全的时同时返回错误
func (r *Refresher) fetchRewardCampaigns(ctx context.Context) ([]map[string]any, error) {
	response, queryErr := r.gqlClient.Do(ctx, gql.MustLookup(gql.OperationRewardCampaigns))
	data, err := asMap(response.Data, "RewardCampaigns.data")
	if err != nil {
		return nil, cmp.Or(queryErr, err)
	}

	campaigns, err := collectRewardCampaigns(data, "", queryErr)
	userCampaigns, userErr := collectRewardCampaigns(optionalMap(data["currentUser"]), "currentUser.", queryErr)
	return append(campaigns, userCampaigns...), cmp.Or(err, userErr)
}
