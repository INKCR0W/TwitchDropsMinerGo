package scheduler

import (
	"cmp"
	"slices"
	"time"
)

// retryGroup 是轮流再试的单位。同一游戏里出过进度的和从没出过的分开，好频道不用等长期没有进度的频道轮完
type retryGroup struct {
	unproven int // 出过进度为 0，从没出过为 1
	game     int
}

func (c rankedChannel) retryGroup() retryGroup {
	group := retryGroup{game: c.rank.game}
	if c.rank.progressedAt.IsZero() {
		group.unproven = 1
	}
	return group
}

// nextRetry 从停滞中的频道里选出该再试的，只再试比 steady 更优先的，没有时返回 nil。
// 组之间最久没有再试失败的先试，组内最久没试的先试
func nextRetry(stalled []rankedChannel, steady *rankedChannel) *rankedChannel {
	failedAt := make(map[retryGroup]time.Time)
	var candidates []rankedChannel
	for _, channel := range stalled {
		group := channel.retryGroup()
		if channel.stall.repeated && channel.stall.at.After(failedAt[group]) {
			failedAt[group] = channel.stall.at
		}
		if channel.retryable && (steady == nil || channel.rank.compare(steady.rank) < 0) {
			candidates = append(candidates, channel)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	next := slices.MinFunc(candidates, func(a, b rankedChannel) int {
		groupA, groupB := a.retryGroup(), b.retryGroup()
		return cmp.Or(
			failedAt[groupA].Compare(failedAt[groupB]),
			cmp.Compare(groupA.unproven, groupB.unproven),
			cmp.Compare(groupA.game, groupB.game),
			a.stall.at.Compare(b.stall.at),
		)
	})
	return &next
}
