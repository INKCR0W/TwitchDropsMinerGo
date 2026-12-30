package pubsub

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"twitchdropsminergo/internal/i18n"
)

const (
	DefaultEndpoint        = "wss://pubsub-edge.twitch.tv/v1"
	DefaultMaxShards       = 8
	DefaultShardTopicLimit = 50
	DefaultListenBatchSize = 20
	DefaultReadTimeout     = 500 * time.Millisecond
	BaseTopics             = 2
	TopicsPerChannel       = 2
	MaxChannels            = ((DefaultMaxShards * DefaultShardTopicLimit) - BaseTopics) / TopicsPerChannel
)

type Category string

const (
	CategoryUser    Category = "User"
	CategoryChannel Category = "Channel"
)

type Name string

const (
	TopicPresence          Name = "Presence"
	TopicDrops             Name = "Drops"
	TopicNotifications     Name = "Notifications"
	TopicCommunityPoints   Name = "CommunityPoints"
	TopicStreamState       Name = "StreamState"
	TopicStreamUpdate      Name = "StreamUpdate"
	TopicChannelDropEvents Name = "ChannelDrops"
)

var topicPrefixes = map[Category]map[Name]string{
	CategoryUser: {
		TopicPresence:        "presence",
		TopicDrops:           "user-drop-events",
		TopicNotifications:   "onsite-notifications",
		TopicCommunityPoints: "community-points-user-v1",
	},
	CategoryChannel: {
		TopicChannelDropEvents: "channel-drop-events",
		TopicStreamState:       "video-playback-by-id",
		TopicStreamUpdate:      "broadcast-settings-update",
		TopicCommunityPoints:   "community-points-channel-v1",
	},
}

type Event struct {
	Topic   Topic
	Message json.RawMessage
}

type Handler func(context.Context, Event) error

type Topic struct {
	targetID int64
	key      string
	handler  Handler
}

func NewTopic(category Category, name Name, targetID int64, handler Handler) (Topic, error) {
	if targetID <= 0 {
		return Topic{}, i18n.Error("pubsub.target_id_not_positive")
	}

	key, err := TopicKey(category, name, targetID)
	if err != nil {
		return Topic{}, err
	}

	return Topic{
		targetID: targetID,
		key:      key,
		handler:  handler,
	}, nil
}

func UserTopic(name Name, userID int64, handler Handler) (Topic, error) {
	return NewTopic(CategoryUser, name, userID, handler)
}

func ChannelTopic(name Name, channelID int64, handler Handler) (Topic, error) {
	return NewTopic(CategoryChannel, name, channelID, handler)
}

func TopicKey(category Category, name Name, targetID int64) (string, error) {
	prefixes, ok := topicPrefixes[category]
	if !ok {
		return "", i18n.Error("pubsub.unsupported_category", "category", strconv.Quote(string(category)))
	}

	prefix, ok := prefixes[name]
	if !ok {
		return "", i18n.Error("pubsub.unsupported_topic", "category", strconv.Quote(string(category)), "topic", strconv.Quote(string(name)))
	}

	return fmt.Sprintf("%s.%d", prefix, targetID), nil
}

func NormalizeTopicKeys(keys []string) []string {
	if len(keys) == 0 {
		return []string{}
	}

	seen := make(map[string]struct{}, len(keys))
	normalized := make([]string, 0, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, key)
	}

	sort.Strings(normalized)
	return normalized
}

func (t Topic) TargetID() int64 {
	return t.targetID
}

func (t Topic) Key() string {
	return t.key
}

func (t Topic) String() string {
	return t.key
}

func (t Topic) Handler() Handler {
	return t.handler
}
