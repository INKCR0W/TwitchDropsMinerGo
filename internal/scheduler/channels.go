package scheduler

import (
	"context"
	"fmt"
	"slices"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/pubsub"
)

// directoryBatchSize 是一次请求查询的目录数上限
const directoryBatchSize = 10

// gameDirectory 是一次目录查询，dropsEnabled 表示只要开启掉宝的频道，奖励活动不限
type gameDirectory struct {
	game         domain.Game
	dropsEnabled bool
}

func (d gameDirectory) equal(other gameDirectory) bool {
	return d.dropsEnabled == other.dropsEnabled && sameGame(d.game, other.game)
}

// fetchDirectories 用一次请求查询多个目录，只在整批失败时返回错误
func (s *Scheduler) fetchDirectories(ctx context.Context, directories []gameDirectory) ([]gql.BatchResult, error) {
	operations := make([]gql.Operation, 0, len(directories))
	for _, directory := range directories {
		filters := []any{}
		if directory.dropsEnabled {
			filters = append(filters, "DROPS_ENABLED")
		}
		operation, err := gql.MustLookup(gql.OperationGameDirectory).WithVariables(map[string]any{
			"limit": s.directoryLimit,
			"slug":  directory.game.Slug(),
			"options": map[string]any{
				"includeRestricted": []any{"SUB_ONLY_LIVE"},
				"systemFilters":     filters,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("构造 GameDirectory 请求失败: %w", err)
		}
		operations = append(operations, operation)
	}

	results, err := s.gqlClient.DoBatch(ctx, operations)
	if err != nil {
		return nil, fmt.Errorf("批量请求 GameDirectory 失败: %w", err)
	}
	return results, nil
}

func parseDirectory(response gql.Response, dropsEnabled bool) ([]domain.Channel, error) {
	data, err := asMap(response.Data, "data")
	if err != nil {
		return nil, err
	}
	gameData := optionalMap(data["game"])
	if len(gameData) == 0 {
		return nil, nil
	}
	streamsData, err := mapFromMap(gameData, "streams")
	if err != nil {
		return nil, err
	}
	edges, err := sliceFromMap(streamsData, "edges")
	if err != nil {
		return nil, err
	}

	channels := make([]domain.Channel, 0, len(edges))
	for index, edgeValue := range edges {
		edgeData, err := asMap(edgeValue, fmt.Sprintf("edges[%d]", index))
		if err != nil {
			return nil, err
		}
		nodeData, err := mapFromMap(edgeData, "node")
		if err != nil {
			return nil, err
		}
		broadcaster := optionalMap(nodeData["broadcaster"])
		if len(broadcaster) == 0 {
			continue
		}

		channelID := int64Value(broadcaster, "id")
		login := stringValue(broadcaster, "login")
		if channelID <= 0 || login == "" {
			continue
		}

		channels = append(channels, domain.Channel{
			ID:          channelID,
			Login:       login,
			DisplayName: stringValue(broadcaster, "displayName"),
			Stream: &domain.Stream{
				BroadcastID:  int64Value(nodeData, "id"),
				Game:         parseGame(optionalMap(nodeData["game"])),
				Viewers:      int(int64Value(nodeData, "viewersCount")),
				Title:        stringValue(nodeData, "title"),
				DropsEnabled: dropsEnabled,
			},
		})
	}

	return channels, nil
}

func (s *Scheduler) canWatch(channel domain.Channel) bool {
	if !channel.Online() {
		return false
	}

	settings := s.settingsCopy()
	wantedGames := s.WantedGames()
	now := s.nowUTC()
	snapshot := s.snapshotCopy()

	if s.channelStalled(channel.ID, now) {
		return false
	}

	for _, campaign := range snapshot.Inventory {
		if !campaignAllowed(campaign, settings) || !campaign.CanEarn(now, &channel, settings.EnableBadgesEmotes, false) {
			continue
		}
		game := channel.CurrentGame()
		if campaign.Game.IsSpecial() ||
			(game != nil && gameInList(*game, wantedGames) && (campaign.IsRewardCampaign || len(campaign.AllowedChannels) > 0 || channel.Stream.DropsEnabled)) {
			return true
		}
	}
	return false
}

func (s *Scheduler) shouldSwitch(channel domain.Channel) bool {
	watching := s.currentWatchingChannel()
	if watching == nil || !s.canWatch(*watching) {
		return true
	}

	channelOrder := s.priorityIndex(channel)
	watchingOrder := s.priorityIndex(*watching)
	return channelOrder < watchingOrder ||
		(channelOrder == watchingOrder && channel.ACLBased && !watching.ACLBased)
}

func (s *Scheduler) removeChannels(channelIDs []int64) {
	s.mu.Lock()
	if slices.Contains(channelIDs, s.selectedChannelID) {
		s.selectedChannelID = 0
	}
	s.mu.Unlock()

	topics := make([]string, 0, len(channelIDs)*2)
	for _, channelID := range channelIDs {
		s.stopWatching(channelID)
		s.tracker.RemoveChannel(channelID)

		streamStateKey, _ := pubsub.TopicKey(pubsub.CategoryChannel, pubsub.TopicStreamState, channelID)
		streamUpdateKey, _ := pubsub.TopicKey(pubsub.CategoryChannel, pubsub.TopicStreamUpdate, channelID)
		topics = append(topics, streamStateKey, streamUpdateKey)
	}
	s.pubsub.RemoveTopics(topics...)
}

func (s *Scheduler) selectedChannel() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.selectedChannelID
}

func (s *Scheduler) currentWatchingChannel() *domain.Channel {
	channel, ok := s.tracker.Channel(s.WatchingChannelID())
	if !ok {
		return nil
	}
	return &channel
}
