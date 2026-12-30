package watch

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/i18n"
)

// 心跳由外层循环每 20 秒重来一次，单个请求反复重试只会拖住换台
const (
	watchRequestMaxAttempts = 2
	playbackTokenTimeout    = 20 * time.Second
)

// SendWatch 完成一次心跳。播放接口说直播已结束时把频道置离线，明确不让播放时返回 ErrPlaybackRefused
func (t *Tracker) SendWatch(ctx context.Context, channelID int64) (bool, error) {
	if t == nil {
		return false, i18n.Error("watch.tracker_not_initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := t.authState.Validate(ctx); err != nil {
		return false, i18n.Error("watch.validate_auth_failed", "error", err)
	}
	channel, ok := t.Channel(channelID)
	if !ok {
		return false, ErrChannelNotTracked
	}
	if !channel.Online() {
		return false, nil
	}

	playlistURL, err := t.fetchStreamPlaylistURL(ctx, channel)
	if err != nil {
		return false, err
	}
	response, err := t.httpClient.Do(ctx, httpclient.Request{
		Method: http.MethodGet,
		URL:    playlistURL,
		// Twitch CDN 会在播放列表返回后断开连接，避免复用即将失效的连接
		Headers:     http.Header{"Connection": {"close"}},
		MaxAttempts: watchRequestMaxAttempts,
	})
	if err != nil {
		if ctx.Err() == nil {
			t.setStreamPlaylistURL(channel, "")
		}
		return false, i18n.Error("watch.fetch_segment_list_failed", "error", err)
	}
	if response.StatusCode != http.StatusOK {
		t.setStreamPlaylistURL(channel, "")
		return false, statusError("watch.segment_list_bad_status", response.StatusCode)
	}
	chunks, err := parsePlaylistURLs(response.Text(), playlistURL)
	if err != nil {
		t.setStreamPlaylistURL(channel, "")
		return false, i18n.Error("watch.parse_segment_list_failed", "error", err)
	}
	for _, chunkURL := range chunks {
		response, err := t.httpClient.Do(ctx, httpclient.Request{
			Method:      http.MethodHead,
			URL:         chunkURL,
			MaxAttempts: watchRequestMaxAttempts,
		})
		if err != nil {
			if ctx.Err() == nil {
				t.setStreamPlaylistURL(channel, "")
			}
			return false, i18n.Error("watch.send_segment_head_failed", "error", err)
		}
		if response.StatusCode != http.StatusOK {
			t.setStreamPlaylistURL(channel, "")
			return false, statusError("watch.segment_head_bad_status", response.StatusCode)
		}
	}
	return true, nil
}

func (t *Tracker) fetchStreamPlaylistURL(ctx context.Context, channel domain.Channel) (string, error) {
	t.mu.Lock()
	tracked := t.channels[channel.ID]
	if tracked != nil && tracked.playbackBroadcastID == channel.Stream.BroadcastID && tracked.playbackURL != "" {
		playlistURL := tracked.playbackURL
		t.mu.Unlock()
		return playlistURL, nil
	}
	t.mu.Unlock()

	operation, err := gql.MustLookup(gql.OperationPlaybackAccessToken).WithVariables(map[string]any{"login": channel.Login})
	if err != nil {
		return "", i18n.Error("watch.build_playback_token_request_failed", "error", err)
	}
	tokenCtx, cancel := context.WithTimeout(ctx, playbackTokenTimeout)
	defer cancel()
	response, err := t.gqlClient.Do(tokenCtx, operation)
	if gql.IsIncomplete(err, "streamPlaybackAccessToken.value", "streamPlaybackAccessToken.signature") {
		return "", i18n.Error("watch.fetch_playback_token_failed", "error", err)
	}
	token, err := nestedMap(response.Data, "data", "streamPlaybackAccessToken")
	if err != nil {
		return "", i18n.Error("watch.parse_playback_token_failed", "error", err)
	}
	value, signature := stringValue(token, "value"), stringValue(token, "signature")
	if value == "" || signature == "" {
		return "", i18n.Error("watch.playback_token_incomplete")
	}
	query := url.Values{"sig": {signature}, "token": {value}}
	masterURL := "https://usher.ttvnw.net/api/channel/hls/" + url.PathEscape(channel.Login) + ".m3u8?" + query.Encode()
	master, err := t.httpClient.Do(ctx, httpclient.Request{
		Method:      http.MethodGet,
		URL:         masterURL,
		MaxAttempts: watchRequestMaxAttempts,
	})
	if err != nil {
		return "", i18n.Error("watch.fetch_stream_playlist_failed", "error", err)
	}
	if master.StatusCode == http.StatusNotFound && t.endBroadcast(channel) {
		return "", i18n.Error("watch.stream_ended")
	}
	if master.StatusCode != http.StatusOK {
		return "", statusError("watch.stream_playlist_bad_status", master.StatusCode)
	}
	qualities, err := parsePlaylistURLs(master.Text(), masterURL)
	if err != nil {
		return "", i18n.Error("watch.parse_stream_playlist_failed", "error", err)
	}
	// 选择最后一个画质，通常是最低画质
	playlistURL := qualities[len(qualities)-1]
	t.setStreamPlaylistURL(channel, playlistURL)
	return playlistURL, nil
}

// statusError 把播放请求的状态码转成错误，4xx 除限流外都算明确拒绝
func statusError(messageKey string, status int) error {
	if status >= 400 && status < 500 && status != http.StatusTooManyRequests {
		return fmt.Errorf("%s: %w: HTTP %d", i18n.T(messageKey), ErrPlaybackRefused, status)
	}
	return fmt.Errorf("%s: HTTP %d", i18n.T(messageKey), status)
}

// endBroadcast 按下播处理这场直播，只处理一次：之后 Twitch 又说同一场在播，再按下播处理会反复换台
func (t *Tracker) endBroadcast(channel domain.Channel) bool {
	broadcastID := channel.Stream.BroadcastID
	ended := false
	t.update(channel.ID, func(tracked *trackedChannel) {
		if tracked.endedBroadcastID == broadcastID {
			return
		}
		tracked.endedBroadcastID = broadcastID
		ended = true
		if current := tracked.channel.Stream; current != nil && current.BroadcastID == broadcastID {
			tracked.goOffline(t.onlineDelay)
		}
	})
	return ended
}

func (t *Tracker) setStreamPlaylistURL(channel domain.Channel, playlistURL string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tracked := t.channels[channel.ID]
	if tracked == nil || tracked.channel == nil || tracked.channel.Stream == nil ||
		tracked.channel.Login != channel.Login || tracked.channel.Stream.BroadcastID != channel.Stream.BroadcastID {
		return
	}
	tracked.playbackBroadcastID = channel.Stream.BroadcastID
	tracked.playbackURL = playlistURL
}

func parsePlaylistURLs(body, playlistURL string) ([]string, error) {
	if !strings.HasPrefix(strings.TrimSpace(body), "#EXTM3U") {
		return nil, i18n.Error("watch.not_m3u8_playlist")
	}
	base, err := url.Parse(playlistURL)
	if err != nil {
		return nil, i18n.Error("watch.playlist_url_invalid")
	}
	var urls []string
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		reference, err := url.Parse(line)
		if err != nil {
			return nil, i18n.Error("watch.playlist_entry_invalid")
		}
		resolved := base.ResolveReference(reference)
		if (resolved.Scheme != "https" && resolved.Scheme != "http") || resolved.Host == "" || resolved.User != nil {
			return nil, i18n.Error("watch.playlist_entry_unsupported")
		}
		urls = append(urls, resolved.String())
	}
	if len(urls) == 0 {
		return nil, i18n.Error("watch.playlist_empty")
	}
	return urls, nil
}
