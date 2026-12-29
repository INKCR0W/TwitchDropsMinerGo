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

// parseDirectory 返回目录里的频道和是否跳过了没查全的条目，一个频道都没查到时返回错误
func parseDirectory(result gql.BatchResult, dropsEnabled bool) (channels []domain.Channel, skipped bool, err error) {
	if gql.IsMissing(result.Err, "game.streams.edges") {
		return nil, false, result.Err
	}
	data, err := asMap(result.Response.Data, "data")
	if err != nil {
		return nil, false, err
	}
	gameData := optionalMap(data["game"])
	if len(gameData) == 0 {
		return nil, false, nil
	}
	streamsData, err := mapFromMap(gameData, "streams")
	if err != nil {
		return nil, false, err
	}
	edges, err := sliceFromMap(streamsData, "edges")
	if err != nil {
		return nil, false, err
	}

	channels = make([]domain.Channel, 0, len(edges))
	for index, edgeValue := range edges {
		node := fmt.Sprintf("game.streams.edges.%d.node", index)
		if gql.IsIncomplete(result.Err, gql.FieldPaths(node, "id", "game.id", "broadcaster.id", "broadcaster.login")...) {
			skipped = true
			continue
		}
		edgeData, err := asMap(edgeValue, fmt.Sprintf("edges[%d]", index))
		if err != nil {
			return nil, false, err
		}
		nodeData, err := mapFromMap(edgeData, "node")
		if err != nil {
			return nil, false, err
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

	if skipped && len(channels) == 0 {
		return nil, false, result.Err
	}
	return channels, skipped, nil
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

func (s *Scheduler) currentWatchingChannel() *domain.Channel {
	channel, ok := s.tracker.Channel(s.WatchingChannelID())
	if !ok {
		return nil
	}
	return &channel
}
