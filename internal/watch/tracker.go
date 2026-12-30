package watch

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/i18n"
)

const (
	DefaultOnlineDelay = 120 * time.Second
	defaultBatchSize   = 20
)

var (
	ErrChannelNotTracked = i18n.Error("watch.channel_not_tracked")
	// ErrPlaybackRefused 表示播放接口或视频服务器明确拒绝，不是网络问题
	ErrPlaybackRefused = i18n.Error("watch.playback_refused")
)

type GQLClient interface {
	Do(context.Context, gql.Operation) (gql.Response, error)
	DoBatch(context.Context, []gql.Operation) ([]gql.BatchResult, error)
}

// HTTPClient 获取直播播放列表并请求视频分片，不经过 GQL
type HTTPClient interface {
	Do(context.Context, httpclient.Request) (httpclient.Response, error)
}

type AuthState interface {
	Validate(context.Context) error
}

type Options struct {
	GQLClient   GQLClient
	HTTPClient  HTTPClient
	AuthState   AuthState
	OnlineDelay time.Duration
	BatchSize   int
	Logger      *slog.Logger
}

type Tracker struct {
	gqlClient   GQLClient
	httpClient  HTTPClient
	authState   AuthState
	logger      *slog.Logger
	onlineDelay time.Duration
	batchSize   int

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	channels map[int64]*trackedChannel
	removed  map[int64]time.Time // 已移除的频道还没到的 trustFrom，重新加入时沿用
	onChange func(before, after domain.Channel)
	wg       sync.WaitGroup
}

type trackedChannel struct {
	playbackURL         string
	playbackBroadcastID int64
	endedBroadcastID    int64 // 播放接口说已经结束的那场直播
	channel             *domain.Channel
	trustFrom           time.Time // 决定采不采信：更早开始的查询不用，由被采信的查询和下播推后
	settledFrom         time.Time // 决定复核完没完：更早开始的查询照用但不结束复核，由开播和设置变化推后
	dropsListed         bool      // 按掉宝过滤的目录列出过它，其他查询都不说明掉宝开关
	cancelRecheck       context.CancelFunc
}

func (c *trackedChannel) stopRecheck() {
	if c.cancelRecheck == nil {
		return
	}
	c.cancelRecheck()
	c.cancelRecheck = nil
	c.channel.PendingStream = false
}

// goOffline 按下播处理，delay 内开始的查询可能还是旧数据
func (c *trackedChannel) goOffline(delay time.Duration) {
	c.trustFrom = time.Now().Add(delay)
	c.stopRecheck()
	c.channel.Stream = nil
}

// apply 写入 startedAt 开始的查询的结果，不采信时什么都不改
func (c *trackedChannel) apply(startedAt time.Time, fetched fetchedChannel) {
	if startedAt.Before(c.trustFrom) {
		return
	}
	c.trustFrom = startedAt
	if !startedAt.Before(c.settledFrom) {
		c.stopRecheck()
	}
	if fetched.DisplayName != "" {
		c.channel.DisplayName = fetched.DisplayName
	}
	c.channel.Stream = cloneStream(fetched.Stream)
	if c.channel.Stream != nil {
		c.channel.Stream.DropsEnabled = c.dropsListed
	}
}

// channelSpec 描述此刻开始的一次查询
type channelSpec struct {
	ID          int64
	Login       string
	DisplayName string
	StartedAt   time.Time
}

func (c *trackedChannel) startQuery() channelSpec {
	return channelSpec{
		ID:          c.channel.ID,
		Login:       c.channel.Login,
		DisplayName: c.channel.DisplayName,
		StartedAt:   time.Now(),
	}
}

type fetchedChannel struct {
	DisplayName string
	Stream      *domain.Stream
}

type streamStateMessage struct {
	Type    string `json:"type"`
	Viewers int    `json:"viewers"`
}

func NewTracker(options Options) (*Tracker, error) {
	if options.GQLClient == nil {
		return nil, i18n.Error("watch.gql_client_required")
	}
	if options.HTTPClient == nil {
		return nil, i18n.Error("watch.http_client_required")
	}
	if options.AuthState == nil {
		return nil, i18n.Error("watch.auth_state_required")
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	onlineDelay := options.OnlineDelay
	if onlineDelay <= 0 {
		onlineDelay = DefaultOnlineDelay
	}

	batchSize := options.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Tracker{
		gqlClient:   options.GQLClient,
		httpClient:  options.HTTPClient,
		authState:   options.AuthState,
		logger:      logger,
		onlineDelay: onlineDelay,
		batchSize:   batchSize,
		ctx:         ctx,
		cancel:      cancel,
		channels:    make(map[int64]*trackedChannel),
		removed:     make(map[int64]time.Time),
	}, nil
}

func (t *Tracker) Close(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	t.cancel()

	t.mu.Lock()
	for _, tracked := range t.channels {
		if tracked != nil {
			tracked.stopRecheck()
		}
	}
	t.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		t.wg.Wait()
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

func (t *Tracker) SetChannelChangeHandler(handler func(before, after domain.Channel)) {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.onChange = handler
}
