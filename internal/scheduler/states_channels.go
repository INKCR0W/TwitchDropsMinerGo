package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/pubsub"
)

// handleChannelsCleanup 移除正在播其他游戏的频道，没有目标游戏时全部移除。
// 不在播的可能正等着开播复核，去留由拉取步骤决定
func (s *Scheduler) handleChannelsCleanup() State {
	wantedGames := s.WantedGames()

	toRemove := make([]int64, 0)
	for _, channel := range s.tracker.Channels() {
		game := channel.CurrentGame()
		if len(wantedGames) == 0 || (!channel.ACLBased && game != nil && !gameInList(*game, wantedGames)) {
			toRemove = append(toRemove, channel.ID)
		}
	}
	s.removeChannels(toRemove)

	if len(wantedGames) == 0 {
		return StateIdle
	}
	return stepAfter(StateChannelsCleanup)
}

// handleChannelsFetch 查询全部来源并原地更新频道，个别来源失败时先用已有频道，整步稍后重试
func (s *Scheduler) handleChannelsFetch(ctx context.Context) (State, error) {
	aclChannels, directories := s.channelSources()
	found := make(map[int64]bool)
	err := errors.Join(
		s.queryACLChannels(ctx, aclChannels, found),
		s.queryDirectories(ctx, directories, found),
	)
	s.keepWatchingChannel(ctx, found)
	s.pruneChannels(found, err == nil)

	channels := s.tracker.Channels()
	s.logChannelsFetchSummary(channels)
	if err := errors.Join(err, s.subscribeChannels(channels)); err != nil {
		return noStep, err
	}
	return stepAfter(StateChannelsFetch), nil
}

// channelSources 列出一小时内可推进的活动要用的限定频道和游戏目录
func (s *Scheduler) channelSources() (map[int64]domain.Channel, []gameDirectory) {
	now := s.nowUTC()
	settings := s.settingsCopy()
	wantedGames := s.WantedGames()

	aclChannels := make(map[int64]domain.Channel)
	var directories []gameDirectory
	for _, campaign := range s.snapshotCopy().Inventory {
		if !gameInList(campaign.Game, wantedGames) ||
			!campaign.CanEarnWithin(now, now.Add(time.Hour), settings.EnableBadgesEmotes) {
			continue
		}
		if len(campaign.AllowedChannels) > 0 {
			for _, channel := range campaign.AllowedChannels {
				aclChannels[channel.ID] = channel
			}
			continue
		}
		directory := gameDirectory{game: campaign.Game, dropsEnabled: !campaign.IsRewardCampaign}
		if !slices.ContainsFunc(directories, directory.equal) {
			directories = append(directories, directory)
		}
	}

	// 整批失败时后面的目录不再查，所以优先的游戏排在前面
	slices.SortStableFunc(directories, func(a, b gameDirectory) int {
		return cmp.Compare(s.priorityIndexByGame(a.game, wantedGames), s.priorityIndexByGame(b.game, wantedGames))
	})

	if len(aclChannels) == 0 && len(directories) == 0 {
		s.logger.Info(
			"当前没有可推进的活动匹配规划游戏",
			"wanted_game_count", len(wantedGames),
			"wanted_games", formatGameNames(wantedGames),
		)
	}
	return aclChannels, directories
}

// queryACLChannels 把限定名单交给跟踪器并查询在播状态，名单里的频道都算有用，记入 found
func (s *Scheduler) queryACLChannels(ctx context.Context, channels map[int64]domain.Channel, found map[int64]bool) error {
	s.tracker.SetACLChannels(slices.Collect(maps.Values(channels)))
	if len(channels) == 0 {
		return nil
	}
	for channelID := range channels {
		found[channelID] = true
	}
	if err := s.tracker.SyncChannels(ctx, slices.Sorted(maps.Keys(channels))...); err != nil {
		return fmt.Errorf("批量同步 ACL 频道失败: %w", err)
	}
	return nil
}

// queryDirectories 分批查询目录，把列出的频道交给跟踪器并记入 found。
// 整批失败时不再查剩下的，继续查多半也要等到请求超时，会一直选不了台
func (s *Scheduler) queryDirectories(ctx context.Context, directories []gameDirectory, found map[int64]bool) error {
	var failures []error
	for len(directories) > 0 {
		batch := directories[:min(len(directories), directoryBatchSize)]
		// 要和跟踪器的时刻比较，nowUTC 会丢掉单调时钟
		startedAt := s.now()
		results, err := s.fetchDirectories(ctx, batch)
		if err != nil {
			failures = append(failures, fmt.Errorf("%d 个频道目录没有查到: %w", len(directories), err))
			break
		}
		for index, result := range results {
			channels, err := parseDirectory(result.Response, batch[index].dropsEnabled)
			if err = cmp.Or(result.Err, err); err != nil {
				failures = append(failures, fmt.Errorf("查询 %s 的频道目录失败: %w", gameName(batch[index].game), err))
				continue
			}
			for _, channel := range channels {
				s.tracker.AddChannel(channel, startedAt)
				found[channel.ID] = true
			}
		}
		directories = directories[len(batch):]
	}
	return errors.Join(failures...)
}

// keepWatchingChannel 单独查询掉出目录前几名的当前频道，仍在播就继续保留
func (s *Scheduler) keepWatchingChannel(ctx context.Context, found map[int64]bool) {
	watching := s.currentWatchingChannel()
	if watching == nil || found[watching.ID] {
		return
	}
	if err := s.tracker.SyncChannels(ctx, watching.ID); err != nil {
		s.logger.Warn("没有查到当前频道是否仍在播", "channel_id", watching.ID, "channel_login", watching.Login, "error", err)
		return
	}
	refreshed, _ := s.tracker.Channel(watching.ID)
	found[watching.ID] = refreshed.Online()
}

// pruneChannels 按优先级裁到上限，来源都查到时再移除这次没有出现的，待上线的频道等复核有结果再定
func (s *Scheduler) pruneChannels(found map[int64]bool, complete bool) {
	kept := 0
	toRemove := make([]int64, 0)
	for _, channel := range s.channelsSliceSortedByPriority() {
		if kept == s.maxChannels || (complete && !found[channel.ID] && !channel.PendingOnline()) {
			toRemove = append(toRemove, channel.ID)
			continue
		}
		kept++
	}
	s.removeChannels(toRemove)
}

// subscribeChannels 每次都提交全部频道，订阅被拒绝的 topic 靠这里重新加入
func (s *Scheduler) subscribeChannels(channels []domain.Channel) error {
	topics := make([]pubsub.Topic, 0, len(channels)*2)
	for _, channel := range channels {
		streamState, err := pubsub.ChannelTopic(pubsub.TopicStreamState, channel.ID, s.handleStreamState)
		if err != nil {
			return err
		}
		streamUpdate, err := pubsub.ChannelTopic(pubsub.TopicStreamUpdate, channel.ID, s.handleStreamUpdate)
		if err != nil {
			return err
		}
		topics = append(topics, streamState, streamUpdate)
	}
	if err := s.pubsub.AddTopics(topics...); err != nil {
		return fmt.Errorf("订阅频道 PubSub topic 失败: %w", err)
	}
	return nil
}

func (s *Scheduler) handleChannelSwitch() State {
	if selected, ok := s.tracker.Channel(s.selectedChannel()); ok && s.canWatch(selected) {
		s.watch(selected.ID)
		return stepAfter(StateChannelSwitch)
	}

	channels := s.channelsSliceSortedByPriority()
	for _, channel := range channels {
		if s.canWatch(channel) && s.shouldSwitch(channel) {
			s.watch(channel.ID)
			return stepAfter(StateChannelSwitch)
		}
	}

	if watching := s.currentWatchingChannel(); watching != nil && s.canWatch(*watching) {
		return stepAfter(StateChannelSwitch)
	}

	s.logNoWatchableChannel(channels)
	return StateIdle
}
