package watch

import (
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestStreamEventsUpdateChannelState(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker, live := newLiveChannelTracker(t)
		goOffline(t, tracker)
		assertTrackedGame(t, tracker, "", false)

		goOnline(t, tracker)
		time.Sleep(DefaultOnlineDelay + singleQueryDuration)
		assertTrackedGame(t, tracker, "Old", false)

		pushViewers(t, tracker)
		if channel, _ := tracker.Channel(1); channel.Stream.Viewers != 77 {
			t.Fatalf("应更新观众数: %+v", channel.Stream)
		}
		assertTrackedGame(t, tracker, "Old", false)

		live.changeGame(t, tracker, "New")
		time.Sleep(DefaultOnlineDelay + singleQueryDuration)
		assertTrackedGame(t, tracker, "New", false)
	})
}

func TestStreamEventsRejectUnusableMessages(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, testTrackerOptions{})
	for _, message := range []string{`{"type":"stream-up"}`, `{"type":"viewcount","viewers":1}`} {
		if err := tracker.ProcessStreamState(t.Context(), 1, json.RawMessage(message)); !errors.Is(err, ErrChannelNotTracked) {
			t.Fatalf("未跟踪的频道应返回 ErrChannelNotTracked: %s: %v", message, err)
		}
	}
	if err := tracker.ProcessStreamUpdate(t.Context(), 1, json.RawMessage(`{}`)); !errors.Is(err, ErrChannelNotTracked) {
		t.Fatalf("未跟踪的频道应返回 ErrChannelNotTracked: %v", err)
	}
	if err := tracker.ProcessStreamState(t.Context(), 1, json.RawMessage(`{"type":"stream-down"}`)); err != nil {
		t.Fatalf("未跟踪的频道下播不是错误: %v", err)
	}
	if tracker.ProcessStreamState(t.Context(), 1, json.RawMessage(`{`)) == nil || tracker.ProcessStreamUpdate(t.Context(), 1, json.RawMessage(`{`)) == nil {
		t.Fatal("无效 JSON 应返回错误")
	}
}
