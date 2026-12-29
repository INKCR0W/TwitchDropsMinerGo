package inventory

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

const (
	rewardCampaignIDPrefix = "reward:"
	defaultRewardImageURL  = "https://static-cdn.jtvnw.net/assets/favicon-32-e29e246c157142c94346.png"
)

var rewardCampaignKeys = []string{
	"rewardCampaignsAvailableToUser",
	"rewardCampaigns",
	"rewardCampaignsInProgress",
}

// rewardCampaignFields 是换算奖励活动时读取的字段，奖励只用第一个，它的名称、图片和活动的链接只用于显示
var rewardCampaignFields = []string{
	"id", "name", "game.id", "game.name", "game.displayName", "game.slug", "startsAt", "endsAt",
	"unlockRequirements.minuteWatchedGoal", "rewards.0.id", "rewards.0.earnableUntil",
}

func rewardCampaignToDropCampaign(data map[string]any, now time.Time) (map[string]any, bool, error) {
	return rewardCampaignToDropCampaignWithProgress(data, now, 0)
}

func rewardCampaignToDropCampaignWithProgress(data map[string]any, now time.Time, currentMinutes int) (map[string]any, bool, error) {
	if len(data) == 0 {
		return nil, false, nil
	}
	if isNilValue(data["game"]) {
		return nil, false, nil
	}

	campaignID := stringValue(data, "id")
	if campaignID == "" {
		return nil, false, fmt.Errorf("reward campaign id 不能为空")
	}
	campaignName := stringValue(data, "name")
	if campaignName == "" {
		return nil, false, fmt.Errorf("reward campaign %q name 不能为空", campaignID)
	}

	game, err := mapFromMap(data, "game")
	if err != nil {
		return nil, false, err
	}

	rewards, err := sliceFromMap(data, "rewards")
	if err != nil {
		return nil, false, err
	}
	reward := firstReward(rewards)
	rewardID := stringValue(reward, "id")
	if rewardID == "" {
		rewardID = campaignID
	}
	rewardName := stringValue(reward, "name")
	if rewardName == "" {
		rewardName = campaignName
	}

	startsAt := stringValue(data, "startsAt")
	endsAt := firstNonEmpty(stringValue(reward, "earnableUntil"), stringValue(data, "endsAt"))
	if startsAt == "" || endsAt == "" {
		return nil, false, fmt.Errorf("reward campaign %q 缺少开始或结束时间", campaignID)
	}
	if parseRewardTime(startsAt).IsZero() || parseRewardTime(endsAt).IsZero() {
		return nil, false, fmt.Errorf("reward campaign %q 时间格式无效", campaignID)
	}

	unlockRequirements := optionalMap(data["unlockRequirements"])
	requiredMinutes := intValue(unlockRequirements, "minuteWatchedGoal")
	if currentMinutes < 0 {
		currentMinutes = 0
	}
	if requiredMinutes > 0 && currentMinutes > requiredMinutes {
		currentMinutes = requiredMinutes
	}

	dropSelf := map[string]any{}
	if currentMinutes > 0 {
		dropSelf["currentMinutesWatched"] = currentMinutes
	}

	drop := map[string]any{
		"id":                     rewardCampaignIDPrefix + rewardID,
		"name":                   rewardName,
		"startAt":                startsAt,
		"endAt":                  endsAt,
		"requiredMinutesWatched": requiredMinutes,
		"preconditionDrops":      []any{},
		"benefitEdges": []any{
			map[string]any{
				"benefit": map[string]any{
					"id":               rewardID,
					"name":             rewardName,
					"distributionType": string(domain.BenefitTypeDirectEntitlement),
					"imageAssetURL":    firstRewardImageURL(reward),
				},
			},
		},
	}
	if len(dropSelf) > 0 {
		drop["self"] = dropSelf
	}

	return map[string]any{
		"id":               rewardCampaignIDPrefix + campaignID,
		"name":             campaignName,
		"game":             cloneMap(game),
		"self":             map[string]any{"isAccountConnected": true},
		"accountLinkURL":   firstNonEmpty(stringValue(data, "externalURL"), stringValue(data, "aboutURL")),
		"startAt":          startsAt,
		"endAt":            endsAt,
		"status":           rewardCampaignStatus(startsAt, endsAt, now),
		"isRewardCampaign": true,
		"allow": map[string]any{
			"isEnabled": false,
			"channels":  []any{},
		},
		"timeBasedDrops": []any{drop},
	}, true, nil
}

func rewardCampaignStatus(startsAt string, endsAt string, now time.Time) string {
	start := parseRewardTime(startsAt)
	end := parseRewardTime(endsAt)
	if !end.After(now.UTC()) {
		return "EXPIRED"
	}
	if start.After(now.UTC()) {
		return "UPCOMING"
	}
	return "ACTIVE"
}

func parseRewardTime(raw string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

func firstReward(rewards []any) map[string]any {
	if len(rewards) == 0 {
		return nil
	}
	return optionalMap(rewards[0])
}

func firstRewardImageURL(reward map[string]any) string {
	for _, key := range []string{"thumbnailImage", "bannerImage"} {
		if imageURL := imageURLFromMap(optionalMap(reward[key])); imageURL != "" {
			return imageURL
		}
	}
	return defaultRewardImageURL
}

func imageURLFromMap(image map[string]any) string {
	for _, key := range []string{"image1xURL", "url"} {
		if url := stringValue(image, key); url != "" {
			return url
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// convertRewardCampaigns 按当前时间和本地分钟数把奖励活动换算成普通活动的结构
func (r *Refresher) convertRewardCampaigns(campaigns []map[string]any, now time.Time) map[string]any {
	completedRewardIDs, rewardProgressMinutes := r.rewardProgressState()
	payload := make(map[string]any)
	seen := make(map[string]struct{})
	for _, campaign := range campaigns {
		campaignID := rewardCampaignIDPrefix + stringValue(campaign, "id")
		if _, completed := completedRewardIDs[campaignID]; completed {
			continue
		}

		converted, ok, err := rewardCampaignToDropCampaignWithProgress(campaign, now, rewardProgressMinutes[campaignID])
		if err != nil {
			r.logger.Warn("跳过无法解析的 reward campaign", "campaign_id", stringValue(campaign, "id"), "error", err)
			continue
		}
		if !ok {
			continue
		}
		if _, exists := seen[campaignID]; exists {
			continue
		}
		seen[campaignID] = struct{}{}
		if !isApplicableStatus(stringValue(converted, "status")) {
			continue
		}
		payload[campaignID] = converted
	}
	return payload
}

// collectRewardCampaigns 收集 root 下查全的奖励活动，prefix 为 root 在响应中的路径。有没查全的时同时返回错误
func collectRewardCampaigns(root map[string]any, prefix string, queryErr error) ([]map[string]any, error) {
	var campaigns []map[string]any
	var incomplete error
	for _, key := range rewardCampaignKeys {
		if gql.IsMissing(queryErr, prefix+key) {
			incomplete = queryErr
			continue
		}
		values, err := sliceFromMap(root, key)
		if err != nil {
			return nil, err
		}
		for index, value := range values {
			path := fmt.Sprintf("%s%s.%d", prefix, key, index)
			if gql.IsIncomplete(queryErr, gql.FieldPaths(path, rewardCampaignFields...)...) {
				incomplete = queryErr
				continue
			}
			if value == nil {
				continue
			}
			campaign, err := asMap(value, path)
			if err != nil {
				return nil, err
			}
			campaigns = append(campaigns, campaign)
		}
	}
	return campaigns, incomplete
}

// addKnownRewardCampaigns 补上 known 中有而 campaigns 中没有的活动
func addKnownRewardCampaigns(campaigns, known []map[string]any) []map[string]any {
	for _, previous := range known {
		if !slices.ContainsFunc(campaigns, func(campaign map[string]any) bool {
			return stringValue(campaign, "id") == stringValue(previous, "id")
		}) {
			campaigns = append(campaigns, previous)
		}
	}
	return campaigns
}

func isApplicableStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "ACTIVE", "UPCOMING":
		return true
	default:
		return false
	}
}
