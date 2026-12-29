package watch

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
)

func TestSendWatchTellsRefusalFromOtherFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status  int
		refused bool
		online  bool
	}{
		{status: http.StatusBadRequest, refused: true, online: true},
		{status: http.StatusForbidden, refused: true, online: true},
		{status: http.StatusNotFound},
		{status: http.StatusTooManyRequests, online: true},
		{status: http.StatusFound, online: true},
		{status: http.StatusServiceUnavailable, online: true},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			t.Parallel()
			tracker := newUsherTracker(t, tc.status)
			_, err := tracker.SendWatch(t.Context(), 88)
			if err == nil || errors.Is(err, ErrPlaybackRefused) != tc.refused {
				t.Fatalf("错误类型不匹配: %v", err)
			}
			if channel, _ := tracker.Channel(88); channel.Online() != tc.online {
				t.Fatalf("在线状态不匹配: %+v", channel)
			}
		})
	}
}

func TestSendWatchTellsVideoServerRefusal(t *testing.T) {
	t.Parallel()
	const playlistURL, chunkURL = "https://cdn.example/live.m3u8", "https://cdn.example/chunk.ts"
	for _, failedURL := range []string{playlistURL, chunkURL} {
		for status, refused := range map[int]bool{
			http.StatusForbidden:          true,
			http.StatusNotFound:           true,
			http.StatusTooManyRequests:    false,
			http.StatusServiceUnavailable: false,
		} {
			t.Run(failedURL+" "+http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				tracker := newTestTracker(t, testTrackerOptions{
					gqlClient: &fakeGQLClient{doFunc: func(context.Context, gql.Operation) (gql.Response, error) {
						return gql.Response{Data: map[string]any{"streamPlaybackAccessToken": map[string]any{"value": "token", "signature": "sig"}}}, nil
					}},
					httpClient: &fakeHTTPClient{callFunc: func(request httpclient.Request) (httpclient.Response, error) {
						switch request.URL {
						case failedURL:
							return httpclient.Response{StatusCode: status}, nil
						case playlistURL:
							return httpclient.Response{StatusCode: http.StatusOK, Body: []byte("#EXTM3U\n" + chunkURL)}, nil
						}
						return httpclient.Response{StatusCode: http.StatusOK, Body: []byte("#EXTM3U\n" + playlistURL)}, nil
					}},
				})
				addChannel(tracker, domain.Channel{ID: 88, Login: "watcher", Stream: &domain.Stream{BroadcastID: 1}})
				if _, err := tracker.SendWatch(t.Context(), 88); err == nil || errors.Is(err, ErrPlaybackRefused) != refused {
					t.Fatalf("错误类型不匹配: %v", err)
				}
				if channel, _ := tracker.Channel(88); !channel.Online() {
					t.Fatal("地址可能只是过期，不应置离线")
				}
			})
		}
	}
}

func TestNotFoundEndsEachBroadcastOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker := newUsherTracker(t, http.StatusNotFound)
		changes := 0
		tracker.SetChannelChangeHandler(func(_, _ domain.Channel) { changes++ })
		sendAfterReportedLive := func(broadcastID int64) error {
			addChannel(tracker, domain.Channel{ID: 88, Login: "watcher", Stream: &domain.Stream{BroadcastID: broadcastID}})
			_, err := tracker.SendWatch(t.Context(), 88)
			return err
		}
		online := func() bool {
			channel, _ := tracker.Channel(88)
			return channel.Online()
		}

		if err := sendAfterReportedLive(1); errors.Is(err, ErrPlaybackRefused) || online() || changes != 1 {
			t.Fatalf("应置离线并通知: err=%v online=%t changes=%d", err, online(), changes)
		}
		addChannel(tracker, domain.Channel{ID: 88, Login: "watcher", Stream: &domain.Stream{BroadcastID: 1}})
		if online() {
			t.Fatal("刚结束时的查询可能还是旧数据，不应采信")
		}

		time.Sleep(DefaultOnlineDelay)
		if err := sendAfterReportedLive(1); !errors.Is(err, ErrPlaybackRefused) || !online() || changes != 1 {
			t.Fatalf("Twitch 仍说同一场在播时应算拒绝播放: err=%v online=%t changes=%d", err, online(), changes)
		}
		if err := sendAfterReportedLive(2); errors.Is(err, ErrPlaybackRefused) || online() || changes != 2 {
			t.Fatalf("新的一场结束时应再次置离线: err=%v online=%t changes=%d", err, online(), changes)
		}
	})
}

func TestNotFoundDoesNotEndNewerBroadcast(t *testing.T) {
	t.Parallel()
	var tracker *Tracker
	tracker = newUsherTrackerFunc(t, func() int {
		addChannel(tracker, domain.Channel{ID: 88, Login: "watcher", Stream: &domain.Stream{BroadcastID: 2}})
		return http.StatusNotFound
	})
	if _, err := tracker.SendWatch(t.Context(), 88); err == nil || errors.Is(err, ErrPlaybackRefused) {
		t.Fatalf("错误类型不匹配: %v", err)
	}
	if channel, _ := tracker.Channel(88); !channel.Online() {
		t.Fatal("请求期间已经开始新的一场，不应置离线")
	}
}

// 取不到播放凭据时不能一直占着心跳循环，也不说明频道有问题
func TestSendWatchGivesUpWaitingForPlaybackToken(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tracker := newTestTracker(t, testTrackerOptions{
			gqlClient: &fakeGQLClient{doFunc: func(ctx context.Context, _ gql.Operation) (gql.Response, error) {
				select {
				case <-ctx.Done():
				case <-time.After(time.Hour):
				}
				return gql.Response{}, ctx.Err()
			}},
		})
		addChannel(tracker, domain.Channel{ID: 88, Login: "watcher", Stream: &domain.Stream{BroadcastID: 1}})
		startedAt := time.Now()
		if _, err := tracker.SendWatch(t.Context(), 88); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrPlaybackRefused) {
			t.Fatalf("错误类型不匹配: %v", err)
		}
		if waited := time.Since(startedAt); waited != playbackTokenTimeout {
			t.Fatalf("应等 %s 后放弃，实际等了 %s", playbackTokenTimeout, waited)
		}
	})
}

func newUsherTracker(t *testing.T, status int) *Tracker {
	t.Helper()
	return newUsherTrackerFunc(t, func() int { return status })
}

// newUsherTrackerFunc 跟踪在播的频道 88，播放接口返回 reply 给出的状态码
func newUsherTrackerFunc(t *testing.T, reply func() int) *Tracker {
	t.Helper()
	tracker := newTestTracker(t, testTrackerOptions{
		gqlClient: &fakeGQLClient{doFunc: func(context.Context, gql.Operation) (gql.Response, error) {
			return gql.Response{Data: map[string]any{"streamPlaybackAccessToken": map[string]any{"value": "token", "signature": "sig"}}}, nil
		}},
		httpClient: &fakeHTTPClient{callFunc: func(httpclient.Request) (httpclient.Response, error) {
			return httpclient.Response{StatusCode: reply()}, nil
		}},
	})
	addChannel(tracker, domain.Channel{ID: 88, Login: "watcher", Stream: &domain.Stream{BroadcastID: 1}})
	return tracker
}
