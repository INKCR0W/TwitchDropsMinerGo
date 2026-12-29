package inventory

import (
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"twitchdropsminergo/internal/domain"
)

var boxArtDimensionsPattern = regexp.MustCompile(`-\d+x\d+(\.(?:jpg|png|gif))$`)

func buildCampaigns(payload map[string]any, claimedBenefits map[string]time.Time, logger *slog.Logger) ([]*domain.DropsCampaign, error) {
	campaigns := make([]*domain.DropsCampaign, 0, len(payload))
	for campaignID, rawCampaign := range payload {
		campaignData, err := asMap(rawCampaign, "campaign."+campaignID)
		if err != nil {
			logger.Warn("跳过无法解析的 campaign", "campaign_id", campaignID, "error", err)
			continue
		}
		if isNilValue(campaignData["game"]) {
			continue
		}

		campaign, err := buildCampaign(campaignData, claimedBenefits)
		if err != nil {
			logger.Warn("跳过无法解析的 campaign", "campaign_id", campaignID, "error", err)
			continue
		}
		campaigns = append(campaigns, campaign)
	}

	return campaigns, nil
}

func buildCampaign(data map[string]any, claimedBenefits map[string]time.Time) (*domain.DropsCampaign, error) {
	gameData, err := mapFromMap(data, "game")
	if err != nil {
		return nil, err
	}

	selfData := optionalMap(data["self"])
	spec := domain.CampaignSpec{
		ID:               stringValue(data, "id"),
		Name:             stringValue(data, "name"),
		Game:             parseGame(gameData),
		Linked:           boolValue(selfData, "isAccountConnected"),
		LinkURL:          stringValue(data, "accountLinkURL"),
		ImageURL:         normalizeBoxArtURL(stringValue(gameData, "boxArtURL")),
		StartsAt:         timeValue(data, "startAt"),
		EndsAt:           timeValue(data, "endAt"),
		Status:           stringValue(data, "status"),
		IsRewardCampaign: boolValue(data, "isRewardCampaign"),
		AllowedChannels:  parseAllowedChannels(data["allow"]),
	}
	if spec.ID == "" {
		return nil, fmt.Errorf("campaign id 不能为空")
	}
	if spec.Name == "" {
		return nil, fmt.Errorf("campaign %q name 不能为空", spec.ID)
	}
	if spec.StartsAt.IsZero() || spec.EndsAt.IsZero() {
		return nil, fmt.Errorf("campaign %q 缺少开始或结束时间", spec.ID)
	}

	dropValues, err := sliceFromMap(data, "timeBasedDrops")
	if err != nil {
		return nil, err
	}
	spec.Drops, err = parseDrops(dropValues, claimedBenefits)
	if err != nil {
		return nil, err
	}

	return domain.NewCampaign(spec)
}

func parseGame(data map[string]any) domain.Game {
	name := stringValue(data, "displayName")
	if name == "" {
		name = stringValue(data, "name")
	}

	return domain.Game{
		ID:       int64Value(data, "id"),
		Name:     name,
		SlugText: stringValue(data, "slug"),
	}
}

func parseAllowedChannels(value any) []domain.Channel {
	allowData := optionalMap(value)
	if len(allowData) == 0 || !allowEnabled(allowData) {
		return nil
	}

	channelsValue, ok := allowData["channels"]
	if !ok || channelsValue == nil {
		return nil
	}

	channelList, ok := channelsValue.([]any)
	if !ok {
		return nil
	}

	channels := make([]domain.Channel, 0, len(channelList))
	for _, item := range channelList {
		channelData := optionalMap(item)
		if len(channelData) == 0 {
			continue
		}

		channelID := int64Value(channelData, "id")
		login := stringValue(channelData, "name")
		if channelID == 0 || login == "" {
			continue
		}

		channels = append(channels, domain.Channel{
			ID:          channelID,
			Login:       login,
			DisplayName: stringValue(channelData, "displayName"),
		})
	}

	return channels
}

func allowEnabled(data map[string]any) bool {
	if len(data) == 0 {
		return false
	}
	value, ok := data["isEnabled"]
	if !ok {
		return true
	}

	enabled, ok := value.(bool)
	if !ok {
		return true
	}
	return enabled
}

// parseClaimedBenefits 跳过没查全的条目，complete 表示没有跳过
func parseClaimedBenefits(values []any) (claimedBenefits map[string]time.Time, complete bool) {
	claimedBenefits = make(map[string]time.Time, len(values))
	complete = true
	for _, item := range values {
		benefit := optionalMap(item)
		benefitID, awardedAt := stringValue(benefit, "id"), timeValue(benefit, "lastAwardedAt")
		if benefitID == "" || awardedAt.IsZero() {
			complete = false
			continue
		}
		claimedBenefits[benefitID] = awardedAt
	}
	return claimedBenefits, complete
}

func normalizeBoxArtURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	return boxArtDimensionsPattern.ReplaceAllString(rawURL, "$1")
}
