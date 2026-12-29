package scheduler

import (
	"testing"

	"twitchdropsminergo/internal/domain"
)

func TestHandleChannelsCleanupRemovesChannelsPlayingOtherGames(t *testing.T) {
	t.Parallel()

	wanted := domain.Game{ID: 1, Name: "Wanted"}
	other := domain.Game{ID: 2, Name: "Other"}

	scheduler := newTestScheduler(t, testSchedulerOptions{})
	scheduler.wantedGames = []domain.Game{wanted}
	trackChannels(scheduler,
		domain.Channel{ID: 1, Login: "offline"},
		domain.Channel{ID: 2, Login: "other", Stream: &domain.Stream{Game: &other}},
		domain.Channel{ID: 3, Login: "acl", ACLBased: true, Stream: &domain.Stream{Game: &other}},
		domain.Channel{ID: 4, Login: "wanted", Stream: &domain.Stream{Game: &wanted}},
	)

	if next := scheduler.handleChannelsCleanup(); next != StateChannelsFetch {
		t.Fatalf("cleanup 后应进入 CHANNELS_FETCH: %s", next)
	}
	for channelID, want := range map[int64]bool{1: true, 2: false, 3: true, 4: true} {
		if _, kept := scheduler.tracker.Channel(channelID); kept != want {
			t.Fatalf("频道 %d 是否保留不匹配: got=%t want=%t", channelID, kept, want)
		}
	}

	scheduler.wantedGames = nil
	scheduler.watchingChannelID, scheduler.selectedChannelID = 4, 3
	if next := scheduler.handleChannelsCleanup(); next != StateIdle {
		t.Fatalf("没有目标游戏时应进入 IDLE: %s", next)
	}
	if status := scheduler.StatusSnapshot(); len(status.Channels) != 0 || status.WatchingChannelID != 0 || status.SelectedChannelID != 0 {
		t.Fatalf("没有目标游戏时应移除全部频道: %+v", status)
	}
}
