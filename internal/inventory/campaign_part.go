package inventory

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/i18n"
)

// progressField 是掉宝所在的字段，进度和领取状态只有库存有
const progressField = "timeBasedDrops"

// campaignFields 是解析活动时读取的字段，按能否单独由别处补上分组，关联链接和图片只用于显示，不在其中。
// 活动列表不一定带 game.slug，所以单独判断；game 没查全时它随整组丢掉，也算没查全
var campaignFields = map[string][]string{
	"name":                    {"name"},
	"game":                    {"game.id", "game.name", "game.displayName"},
	"game.slug":               {"game.id", "game.name", "game.displayName", "game.slug"},
	"self.isAccountConnected": {"self.isAccountConnected"},
	"startAt":                 {"startAt"},
	"endAt":                   {"endAt"},
	"status":                  {"status"},
	"allow":                   {"allow.isEnabled", "allow.channels.*.id", "allow.channels.*.name"},
	progressField:             gql.FieldPaths(progressField+".*", dropFields...),
}

var errNoCampaign = i18n.Error("inventory.campaign_not_in_response")

// campaignPart 是一个活动在一次查询中的数据。没查全的字段已从 data 删除，记在 missing 里，查到的 null 仍留在 data
type campaignPart struct {
	data    map[string]any
	missing []string
	err     error // 没查全的原因，查全时为 nil
}

func newCampaignPart(data map[string]any, path string, queryErr error) campaignPart {
	part := campaignPart{data: cloneMap(data)}
	for name, fields := range campaignFields {
		if data == nil || gql.IsIncomplete(queryErr, gql.FieldPaths(path, fields...)...) {
			parent, key := fieldParent(part.data, name)
			delete(parent, key)
			part.missing = append(part.missing, name)
			part.err = cmp.Or(queryErr, errNoCampaign)
		}
	}
	return part
}

// parseCampaignParts 按 ID 返回列表中的活动，没有 ID 的条目无法对应，略过
func parseCampaignParts(values []any, path string, queryErr error) map[string]campaignPart {
	parts := make(map[string]campaignPart, len(values))
	for index, value := range values {
		data := optionalMap(value)
		if id := stringValue(data, "id"); id != "" {
			parts[id] = newCampaignPart(data, fmt.Sprintf("%s.%d", path, index), queryErr)
		}
	}
	return parts
}

// hasProgress 表示掉宝都带有进度和领取状态，不用靠已领奖励推断
func (p campaignPart) hasProgress() bool {
	drops, _ := sliceFromMap(p.data, progressField)
	return len(drops) > 0 && !slices.ContainsFunc(drops, func(drop any) bool {
		return len(optionalMap(optionalMap(drop)["self"])) == 0
	})
}

// mayBeApplicable 状态没查到时也返回 true
func (p campaignPart) mayBeApplicable() bool {
	return isApplicableStatus(stringValue(p.data, "status")) || slices.Contains(p.missing, "status")
}

// mergeCampaign 合并各次查询的数据，靠前的优先。complete 表示没查到的字段都由别的查询补上了
func mergeCampaign(parts ...campaignPart) (merged map[string]any, complete bool, err error) {
	complete = true
	for _, part := range parts {
		if merged, err = mergeMaps(merged, part.data); err != nil {
			return nil, false, err
		}
	}
	for _, part := range parts {
		for _, name := range part.missing {
			parent, key := fieldParent(merged, name)
			if _, known := parent[key]; !known {
				complete = false
			}
		}
	}
	return merged, complete, nil
}

// fieldParent 返回 name 最后一段所在的对象和这一段
func fieldParent(data map[string]any, name string) (map[string]any, string) {
	if parent, key, nested := strings.Cut(name, "."); nested {
		return optionalMap(data[parent]), key
	}
	return data, name
}
