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
	stalled      int       // 停滞后还没恢复为 1。不影响奖励活动的停滞也算，同样能挂奖励时先看普通活动也有进度的
	progressedAt time.Time // 停滞中的频道里最近有过进展的先看
}

func (r channelRank) compare(other channelRank) int {
	return cmp.Or(
		r.avoidedUntil.Compare(other.avoidedUntil),
		cmp.Compare(r.game, other.game),
		cmp.Compare(r.unrestricted, other.unrestricted),
		cmp.Compare(r.stalled, other.stalled),
		other.progressedAt.Compare(r.progressedAt),
	)
}

// rankedChannel 是能看的频道和选台的依据
type rankedChannel struct {
	domain.Channel
	rank      channelRank
	stall     channelStall
	retryable bool // 停滞影响要挂的活动，但不再回避
}

// plannedRank 只按游戏规划和是否限定排，不看停滞和手动选中
func (s *Scheduler) plannedRank(channel domain.Channel, wantedGames []domain.Game) channelRank {
	rank := channelRank{game: s.priorityIndexByGameForChannel(channel, wantedGames), unrestricted: 1}
	if channel.ACLBased {
		rank.unrestricted = 0
	}
	return rank
}

// rankChannelLocked 给频道排先后，不在播或没有活动能推进时 watchable 为 false
func (s *Scheduler) rankChannelLocked(channel domain.Channel, now time.Time) (ranked rankedChannel, watchable bool) {
	if !channel.Online() {
		return rankedChannel{}, false
	}
	campaign := s.activeCampaignLocked(now, &channel)
	if campaign == nil {
		return rankedChannel{}, false
	}

	record := s.records[channel.ID]
	rank := s.plannedRank(channel, s.wantedGames)
	if channel.ID == s.selectedChannelID {
		rank.game = -1
	}
	if s.stallTimeoutLocked() == 0 || !record.stall.active() {
		return rankedChannel{Channel: channel, rank: rank}, true
	}
	rank.stalled, rank.progressedAt = 1, record.progressedAt
	affected := record.stall.on(campaign).active()
	if affected {
		rank.avoidedUntil = s.avoidedUntilLocked(record.stall, now)
	}
	return rankedChannel{channel, rank, record.stall, affected && rank.avoidedUntil.IsZero()}, true
}

// bestChannel 返回最该看的频道，并列时取排在前面的。有停滞中的频道比它更优先、又不再回避时，先再试一个
func (s *Scheduler) bestChannel(channels []domain.Channel) (best domain.Channel, found bool) {
	now := s.nowUTC()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var steady *rankedChannel // 不算再试的频道里最该看的
	var stalled []rankedChannel
	for _, channel := range channels {
		ranked, watchable := s.rankChannelLocked(channel, now)
		if !watchable {
			continue
		}
		if ranked.stall.active() {
			stalled = append(stalled, ranked)
		}
		if !ranked.retryable && (steady == nil || ranked.rank.compare(steady.rank) < 0) {
			steady = &ranked
		}
	}

	if retry := nextRetry(stalled, steady); retry != nil {
		return retry.Channel, true
	}
	if steady == nil {
		return domain.Channel{}, false
	}
	return steady.Channel, true
}

// shouldSwitch 返回频道是否比正在看的更该看，并列时不换
func (s *Scheduler) shouldSwitch(channel domain.Channel) bool {
	watching := s.currentWatchingChannel()
	now := s.nowUTC()
	s.mu.RLock()
	defer s.mu.RUnlock()
	candidate, watchable := s.rankChannelLocked(channel, now)
	if !watchable || watching == nil {
		return watchable
	}
	current, watchable := s.rankChannelLocked(*watching, now)
	return !watchable || candidate.rank.compare(current.rank) < 0
}
