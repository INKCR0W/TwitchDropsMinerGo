package scheduler

import (
	"fmt"
	"strconv"
	"strings"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
)

// dropChain 是普通活动里依次解锁的掉宝。看满后不推送认领，查询也不再返回会话，刷新才带回认领 ID
type dropChain struct {
	count   int
	minutes int // 每个掉宝要看多久
}

func (c dropChain) dropID(campaignID string, index int) string {
	if index == 0 {
		return campaignID + "-drop"
	}
	return fmt.Sprintf("%s-drop-%d", campaignID, index+1)
}

// currentDrop 返回正在计时的掉宝，当前掉宝已看满但没有领取时 unlocked 为 false
func (b *stallBackend) currentDrop(campaignID string) (dropID string, minutes int, unlocked bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	index := b.claimed[campaignID]
	minutes = int(b.watched[campaignID].Minutes()) - index*b.chain.minutes
	return b.chain.dropID(campaignID, index), minutes, campaignID != "" && index < b.chain.count && minutes < b.chain.minutes
}

func (b *stallBackend) claimedDrops(campaignID string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.claimed[campaignID]
}

func (b *stallBackend) dropSpecs(spec domain.CampaignSpec) []domain.TimedDropSpec {
	claimed, watched := b.claimedDrops(spec.ID), b.minutes(spec.ID)
	drops := make([]domain.TimedDropSpec, 0, b.chain.count)
	for index := range b.chain.count {
		drop := spec.Drops[0]
		drop.ID = b.chain.dropID(spec.ID, index)
		drop.RequiredMinutes = b.chain.minutes
		drop.RealCurrentMinutes = min(max(watched-index*b.chain.minutes, 0), b.chain.minutes)
		drop.IsClaimed = index < claimed
		if index == claimed && drop.RealCurrentMinutes == drop.RequiredMinutes {
			drop.ClaimID = spec.ID + "#" + strconv.Itoa(index)
		}
		if index > 0 {
			drop.PreconditionDropIDs = []string{drops[index-1].ID}
		}
		drops = append(drops, drop)
	}
	return drops
}

func (b *stallBackend) claim(operation gql.Operation) gql.Response {
	claimID := operation.Variables["input"].(map[string]any)["dropInstanceID"].(string)
	campaignID, index, _ := strings.Cut(claimID, "#")
	b.mu.Lock()
	defer b.mu.Unlock()
	if index == strconv.Itoa(b.claimed[campaignID]) {
		b.claimed[campaignID]++
	}
	return gql.Response{Data: map[string]any{"claimDropRewards": map[string]any{"status": "ELIGIBLE_FOR_ALL"}}}
}
