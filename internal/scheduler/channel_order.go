package scheduler

import (
	"cmp"
	"math"
	"slices"
	"time"

	"twitchdropsminergo/internal/domain"
)

func (s *Scheduler) sortChannelsByPriority(channels []domain.Channel, wantedGames []domain.Game) {
	slices.SortStableFunc(channels, func(a, b domain.Channel) int {
		return cmp.Or(
			s.plannedRank(a, wantedGames).compare(s.plannedRank(b, wantedGames)),
			cmp.Compare(viewerSortKey(b), viewerSortKey(a)),
		)
	})
}

func (s *Scheduler) priorityIndexByGameForChannel(channel domain.Channel, wantedGames []domain.Game) int {
	game := channel.CurrentGame()
	if game == nil {
		return math.MaxInt
	}
	return s.priorityIndexByGame(*game, wantedGames)
}

func (s *Scheduler) priorityIndexByGame(game domain.Game, wantedGames []domain.Game) int {
	for index, wantedGame := range wantedGames {
		if sameGame(game, wantedGame) {
			return index
		}
	}
	return math.MaxInt
}

func (s *Scheduler) channelsSliceSortedByPriority() []domain.Channel {
	channels := s.tracker.Channels()
	s.sortChannelsByPriority(channels, s.WantedGames())
	return channels
}

// channelRank 决定先看哪个频道，按字段顺序比较，小的优先
type channelRank struct {
	avoidedUntil time.Time // 原定回避到什么时候，不在回避时为零值，所以回避中的排在最后，先到期的先看
	game         int       // 游戏的规划顺序，手动选中的频道在所有游戏之前
	unrestricted int       // 限定频道为 0，其他为 1
	stallCount   int       // 不影响奖励活动的停滞也算，同样能挂奖励时先看普通活动也有进度的
	stalledAt    time.Time // 最近停滞的先看，好频道短暂卡住后不用等长期没有进度的频道轮完
}

func (r channelRank) compare(other channelRank) int {
	return cmp.Or(
		r.avoidedUntil.Compare(other.avoidedUntil),
		cmp.Compare(r.game, other.game),
		cmp.Compare(r.unrestricted, other.unrestricted),
		cmp.Compare(r.stallCount, other.stallCount),
		other.stalledAt.Compare(r.stalledAt),
	)
}

// plannedRank 只按游戏规划和是否限定排，不看停滞和手动选中
func (s *Scheduler) plannedRank(channel domain.Channel, wantedGames []domain.Game) channelRank {
	rank := channelRank{game: s.priorityIndexByGameForChannel(channel, wantedGames), unrestricted: 1}
	if channel.ACLBased {
		rank.unrestricted = 0
	}
	return rank
}

// rankChannel 返回频道的先后，不在播或没有活动能推进时 watchable 为 false
func (s *Scheduler) rankChannel(channel domain.Channel) (rank channelRank, watchable bool) {
	if !channel.Online() {
		return channelRank{}, false
	}
	now := s.nowUTC()
	s.mu.RLock()
	defer s.mu.RUnlock()
	campaign := s.activeCampaignLocked(now, &channel)
	if campaign == nil {
		return channelRank{}, false
	}

	stall := s.stalls[channel.ID]
	rank = s.plannedRank(channel, s.wantedGames)
	rank.avoidedUntil = s.avoidedUntilLocked(stall.on(campaign), now)
	rank.stallCount, rank.stalledAt = stall.count, stall.at
	if channel.ID == s.selectedChannelID {
		rank.game = -1
	}
	return rank, true
}

// bestChannel 返回最该看的频道，并列时取排在前面的
func (s *Scheduler) bestChannel(channels []domain.Channel) (best domain.Channel, found bool) {
	var bestRank channelRank
	for _, channel := range channels {
		if rank, watchable := s.rankChannel(channel); watchable && (!found || rank.compare(bestRank) < 0) {
			best, bestRank, found = channel, rank, true
		}
	}
	return best, found
}

// shouldSwitch 返回频道是否比正在看的更该看，并列时不换
func (s *Scheduler) shouldSwitch(channel domain.Channel) bool {
	rank, watchable := s.rankChannel(channel)
	if !watchable {
		return false
	}
	watching := s.currentWatchingChannel()
	if watching == nil {
		return true
	}
	current, watchable := s.rankChannel(*watching)
	return !watchable || rank.compare(current) < 0
}
