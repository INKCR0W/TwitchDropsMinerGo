package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func (t *Tracker) ProcessStreamState(ctx context.Context, channelID int64, message json.RawMessage) error {
	if t == nil {
		return fmt.Errorf("watch 跟踪器未初始化")
	}

	var parsed streamStateMessage
	if err := json.Unmarshal(message, &parsed); err != nil {
		return fmt.Errorf("解析 StreamState 消息失败: %w", err)
	}

	switch strings.TrimSpace(parsed.Type) {
	case "viewcount":
		return t.updateViewers(channelID, parsed.Viewers)
	case "stream-down":
		// 只有下播之后不能用旧数据，否则死频道会被写回在线
		t.update(channelID, func(tracked *trackedChannel) {
			tracked.trustFrom = time.Now().Add(t.onlineDelay)
			tracked.stopRecheck()
			tracked.channel.Stream = nil
		})
	case "stream-up":
		return t.recheckAfterEvent(channelID, true)
	}
	return nil
}

func (t *Tracker) ProcessStreamUpdate(ctx context.Context, channelID int64, message json.RawMessage) error {
	if t == nil {
		return fmt.Errorf("watch 跟踪器未初始化")
	}
	if len(message) > 0 && !json.Valid(message) {
		return fmt.Errorf("解析 StreamUpdate 消息失败: 无效 JSON")
	}

	return t.recheckAfterEvent(channelID, false)
}

// recheckAfterEvent 保证 Twitch 的查询数据跟上事件后会再查一次，startsStream 表示事件说明频道开播了
func (t *Tracker) recheckAfterEvent(channelID int64, startsStream bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	tracked, ok := t.channels[channelID]
	if !ok {
		return ErrChannelNotTracked
	}
	tracked.settledFrom = time.Now().Add(t.onlineDelay)
	tracked.channel.PendingStream = tracked.channel.PendingStream || startsStream
	t.startRecheckLocked(tracked, t.onlineDelay)
	return nil
}

// updateViewers 更新观众数，离线的频道有观众说明已经开播
func (t *Tracker) updateViewers(channelID int64, viewers int) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	tracked, ok := t.channels[channelID]
	if !ok {
		return ErrChannelNotTracked
	}
	if tracked.channel.Stream != nil {
		tracked.channel.Stream.Viewers = viewers
		return nil
	}
	tracked.channel.PendingStream = true
	t.startRecheckLocked(tracked, time.Until(tracked.trustFrom))
	return nil
}
