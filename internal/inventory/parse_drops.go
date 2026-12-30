package inventory

import (
	"fmt"
	"strconv"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/i18n"
)

// dropFields 是解析一个掉宝时读取的字段，名称只用于显示，没查到时留空
var dropFields = []string{
	"id", "startAt", "endAt", "requiredMinutesWatched", "preconditionDrops.*.id",
	"self.isClaimed", "self.dropInstanceID", "self.currentMinutesWatched",
	"benefitEdges.*.benefit.id", "benefitEdges.*.benefit.distributionType",
}

func parseDrops(values []any, claimedBenefits map[string]time.Time) ([]domain.TimedDropSpec, error) {
	drops := make([]domain.TimedDropSpec, 0, len(values))
	for index, item := range values {
		dropData, err := asMap(item, fmt.Sprintf("timeBasedDrops[%d]", index))
		if err != nil {
			return nil, err
		}

		drop, err := parseDrop(dropData, claimedBenefits)
		if err != nil {
			return nil, err
		}
		drops = append(drops, drop)
	}

	return drops, nil
}

func parseDrop(data map[string]any, claimedBenefits map[string]time.Time) (domain.TimedDropSpec, error) {
	startsAt := timeValue(data, "startAt")
	endsAt := timeValue(data, "endAt")
	benefits, err := parseBenefits(data["benefitEdges"])
	if err != nil {
		return domain.TimedDropSpec{}, err
	}

	selfData := optionalMap(data["self"])
	isClaimed := boolValue(selfData, "isClaimed")
	if len(selfData) == 0 {
		isClaimed = inferClaimedByBenefits(benefits, claimedBenefits, startsAt, endsAt)
	}

	requiredMinutes, hasRequiredMinutes := int64ValuePresent(data, "requiredMinutesWatched")
	spec := domain.TimedDropSpec{
		ID:                  stringValue(data, "id"),
		Name:                stringValue(data, "name"),
		Benefits:            benefits,
		StartsAt:            startsAt,
		EndsAt:              endsAt,
		ClaimID:             stringValue(selfData, "dropInstanceID"),
		IsClaimed:           isClaimed,
		PreconditionDropIDs: parsePreconditionDropIDs(data["preconditionDrops"]),
		RealCurrentMinutes:  intValue(selfData, "currentMinutesWatched"),
		RequiredMinutes:     int(requiredMinutes),
	}
	if spec.ID == "" {
		return domain.TimedDropSpec{}, i18n.Error("inventory.drop_id_empty")
	}
	if spec.StartsAt.IsZero() || spec.EndsAt.IsZero() {
		return domain.TimedDropSpec{}, i18n.Error("inventory.drop_time_missing", "drop_id", strconv.Quote(spec.ID))
	}
	if !hasRequiredMinutes {
		return domain.TimedDropSpec{}, i18n.Error("inventory.drop_required_minutes_missing", "drop_id", strconv.Quote(spec.ID))
	}

	return spec, nil
}

func parseBenefits(value any) ([]domain.Benefit, error) {
	if value == nil {
		return nil, nil
	}

	edges, err := asSlice(value, "benefitEdges")
	if err != nil {
		return nil, err
	}

	benefits := make([]domain.Benefit, 0, len(edges))
	for index, edge := range edges {
		edgeData, err := asMap(edge, fmt.Sprintf("benefitEdges[%d]", index))
		if err != nil {
			return nil, err
		}
		benefitData, err := mapFromMap(edgeData, "benefit")
		if err != nil {
			return nil, err
		}

		benefits = append(benefits, domain.Benefit{
			ID:   stringValue(benefitData, "id"),
			Type: domain.ParseBenefitType(stringValue(benefitData, "distributionType")),
		})
	}

	return benefits, nil
}

func inferClaimedByBenefits(benefits []domain.Benefit, claimedBenefits map[string]time.Time, startsAt time.Time, endsAt time.Time) bool {
	awarded := false
	for _, benefit := range benefits {
		awardedAt, ok := claimedBenefits[benefit.ID]
		if !ok {
			continue
		}
		if awardedAt.Before(startsAt) || !awardedAt.Before(endsAt) {
			return false
		}
		awarded = true
	}

	return awarded
}

func parsePreconditionDropIDs(value any) []string {
	dropList, ok := value.([]any)
	if !ok {
		return nil
	}

	result := make([]string, 0, len(dropList))
	for _, item := range dropList {
		dropData := optionalMap(item)
		if dropID := stringValue(dropData, "id"); dropID != "" {
			result = append(result, dropID)
		}
	}

	return result
}
