package scheduler

import (
	"context"
	"encoding/json"
	"strings"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/pubsub"
)

func (s *Scheduler) handleStreamState(ctx context.Context, event pubsub.Event) error {
	return s.tracker.ProcessStreamState(ctx, event.Topic.TargetID(), event.Message)
}

func (s *Scheduler) handleStreamUpdate(ctx context.Context, event pubsub.Event) error {
	return s.tracker.ProcessStreamUpdate(ctx, event.Topic.TargetID(), event.Message)
}

func (s *Scheduler) handleDropEvent(ctx context.Context, event pubsub.Event) error {
	var message dropEventMessage
	if err := json.Unmarshal(event.Message, &message); err != nil {
		return i18n.Error("scheduler.drop_event_parse_failed", "error", err)
	}

	switch message.Type {
	case "drop-progress":
		s.processDropProgress(message)
	case "drop-claim":
		return s.processDropClaim(ctx, message)
	}

	return nil
}

func (s *Scheduler) handleNotificationEvent(ctx context.Context, event pubsub.Event) error {
	var message notificationEventMessage
	if err := json.Unmarshal(event.Message, &message); err != nil {
		return i18n.Error("scheduler.notification_event_parse_failed", "error", err)
	}

	if message.Type != "create-notification" {
		return nil
	}

	notification := message.Data.Notification
	switch notification.Type {
	case "user_drop_reward_reminder_notification", "quests_viewer_reward_campaign_earned_emote":
		s.requestStep(StateInventoryFetch)
		if strings.TrimSpace(notification.ID) == "" {
			s.logger.Warn("scheduler.notification_id_missing", "type", notification.Type)
			return nil
		}
		if err := s.deleteNotification(ctx, notification.ID); err != nil {
			return i18n.Error("scheduler.notification_delete_failed", "error", err)
		}
	}

	return nil
}

func (s *Scheduler) onChannelChange(_, after domain.Channel) {
	if s == nil || after.ID <= 0 {
		return
	}

	// 主循环可能正按变化前的状态准备停看，所以正在看的频道一有变化就重新选
	if s.WatchingChannelID() == after.ID || s.shouldSwitch(after) {
		s.requestStep(StateChannelSwitch)
	}
}

func (s *Scheduler) ensureUserTopics() error {
	userID := s.authState.Snapshot().UserID
	if userID <= 0 {
		return i18n.Error("scheduler.user_id_missing")
	}

	s.mu.Lock()
	s.userTopicUserID = userID
	s.mu.Unlock()

	dropTopic, err := pubsub.UserTopic(pubsub.TopicDrops, userID, s.handleDropEvent)
	if err != nil {
		return err
	}
	notificationTopic, err := pubsub.UserTopic(pubsub.TopicNotifications, userID, s.handleNotificationEvent)
	if err != nil {
		return err
	}
	return s.pubsub.AddTopics(dropTopic, notificationTopic)
}
