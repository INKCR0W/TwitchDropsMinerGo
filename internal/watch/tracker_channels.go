package watch

import (
	"reflect"

	"twitchdropsminergo/internal/domain"
)

func (t *Tracker) AddChannel(channel domain.Channel) {
	if t == nil || channel.ID <= 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	cloned := cloneChannel(&channel)
	cloned.PendingStream = false // 是否在等待复核由跟踪器自己决定
	if existing, ok := t.channels[channel.ID]; ok && existing != nil {
		if cloned.DisplayName == "" {
			cloned.DisplayName = existing.channel.DisplayName
		}
		if cloned.Stream == nil {
			cloned.Stream = cloneStream(existing.channel.Stream)
		}
		cloned.PendingStream = existing.channel.PendingStream
		existing.updatedSeq = t.nextSequenceLocked()
		existing.channel = &cloned
		return
	}

	t.channels[channel.ID] = &trackedChannel{
		channel:    &cloned,
		updatedSeq: t.nextSequenceLocked(),
	}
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

func (t *Tracker) applyFetched(spec channelSpec, fetched fetchedChannel) {
	var (
		before  domain.Channel
		after   domain.Channel
		handler func(before, after domain.Channel)
		changed bool
	)

	t.mu.Lock()
	defer func() {
		t.mu.Unlock()
		if changed && handler != nil {
			handler(before, after)
		}
	}()

	tracked, ok := t.channels[spec.ID]
	if !ok || tracked == nil || tracked.channel == nil {
		return
	}
	if spec.StartSeq < tracked.updatedSeq {
		return
	}
	before = cloneChannel(tracked.channel)

	tracked.updatedSeq = spec.StartSeq
	if spec.StartSeq > tracked.eventSeq {
		tracked.stopRecheck()
	}
	if fetched.DisplayName != "" {
		tracked.channel.DisplayName = fetched.DisplayName
	}
	tracked.channel.Stream = cloneStream(fetched.Stream)
	after = cloneChannel(tracked.channel)
	handler = t.onChange
	changed = !reflect.DeepEqual(before, after)
}

func (t *Tracker) setOffline(channelID int64) {
	var (
		before  domain.Channel
		after   domain.Channel
		handler func(before, after domain.Channel)
		changed bool
	)

	t.mu.Lock()
	defer func() {
		t.mu.Unlock()
		if changed && handler != nil {
			handler(before, after)
		}
	}()

	tracked, ok := t.channels[channelID]
	if !ok || tracked == nil || tracked.channel == nil {
		return
	}
	before = cloneChannel(tracked.channel)
	tracked.updatedSeq = t.nextSequenceLocked()
	tracked.stopRecheck()
	tracked.channel.Stream = nil
	after = cloneChannel(tracked.channel)
	handler = t.onChange
	changed = !reflect.DeepEqual(before, after)
}
