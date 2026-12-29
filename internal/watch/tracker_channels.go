package watch

import (
	"maps"
	"reflect"
	"slices"
	"time"

	"twitchdropsminergo/internal/domain"
)

// AddChannel 加入 startedAt 开始查询的目录里的频道，已在跟踪的更新直播信息
func (t *Tracker) AddChannel(channel domain.Channel, startedAt time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	tracked := t.trackLocked(channel, startedAt)
	if channel.Stream == nil {
		return
	}
	tracked.dropsListed = tracked.dropsListed || channel.Stream.DropsEnabled
	stream := *channel.Stream
	if known := tracked.channel.Stream; tracked.channel.ACLBased && known != nil && sameBroadcast(known, &stream) {
		// 目录不说明可推进的活动。限定频道每次拉取都会重新查，普通频道不会，沿用会一直是旧的
		stream.OfferedCampaignIDs = known.OfferedCampaignIDs
	}
	tracked.apply(startedAt, fetchedChannel{DisplayName: channel.DisplayName, Stream: &stream})
}

// SetACLChannels 把限定频道换成 channels，还没跟踪的一并加入，不在其中的变回普通频道
func (t *Tracker) SetACLChannels(channels []domain.Channel) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, tracked := range t.channels {
		tracked.channel.ACLBased = false
	}
	for _, channel := range channels {
		t.trackLocked(channel, time.Now()).channel.ACLBased = true
	}
}

// trackLocked 返回跟踪中的频道，还没有时加入。更早开始的查询不属于它，移除前的事件也仍然有效
func (t *Tracker) trackLocked(channel domain.Channel, trustFrom time.Time) *trackedChannel {
	tracked, ok := t.channels[channel.ID]
	if !ok {
		if previous := t.removed[channel.ID]; previous.After(trustFrom) {
			trustFrom = previous
		}
		tracked = &trackedChannel{
			channel:   &domain.Channel{ID: channel.ID, DisplayName: channel.DisplayName},
			trustFrom: trustFrom,
		}
		t.channels[channel.ID] = tracked
	}
	tracked.channel.Login = channel.Login
	return tracked
}

// sameBroadcast 判断两者是否同一场直播和游戏，换了之后可推进的活动要重新查
func sameBroadcast(a, b *domain.Stream) bool {
	return a.BroadcastID == b.BroadcastID && gameID(a) == gameID(b)
}

func gameID(stream *domain.Stream) int64 {
	if stream.Game == nil {
		return 0
	}
	return stream.Game.ID
}

func (t *Tracker) RemoveChannel(channelID int64) {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	tracked, ok := t.channels[channelID]
	if !ok || tracked == nil {
		return
	}
	tracked.stopRecheck()
	delete(t.channels, channelID)

	t.removed[channelID] = tracked.trustFrom
	maps.DeleteFunc(t.removed, func(_ int64, trustFrom time.Time) bool { return time.Until(trustFrom) <= 0 })
}

func (t *Tracker) Channel(channelID int64) (domain.Channel, bool) {
	if t == nil {
		return domain.Channel{}, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	tracked, ok := t.channels[channelID]
	if !ok || tracked == nil || tracked.channel == nil {
		return domain.Channel{}, false
	}

	return cloneChannel(tracked.channel), true
}

// Channels 返回全部频道，按 ID 排序
func (t *Tracker) Channels() []domain.Channel {
	t.mu.Lock()
	defer t.mu.Unlock()

	channels := make([]domain.Channel, 0, len(t.channels))
	for _, channelID := range slices.Sorted(maps.Keys(t.channels)) {
		channels = append(channels, cloneChannel(t.channels[channelID].channel))
	}
	return channels
}

// update 修改跟踪中的频道，有变化时在释放锁之后通知
func (t *Tracker) update(channelID int64, change func(*trackedChannel)) {
	t.mu.Lock()
	tracked, ok := t.channels[channelID]
	if !ok {
		t.mu.Unlock()
		return
	}
	before := cloneChannel(tracked.channel)
	change(tracked)
	after := cloneChannel(tracked.channel)
	handler := t.onChange
	t.mu.Unlock()

	if handler != nil && !reflect.DeepEqual(before, after) {
		handler(before, after)
	}
}
