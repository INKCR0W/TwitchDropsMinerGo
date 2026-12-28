package watch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
)

const (
	DefaultOnlineDelay = 120 * time.Second
	defaultBatchSize   = 20
)

var (
	ErrChannelNotTracked = errors.New("watch 频道未纳入跟踪")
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
	Clock       func() time.Time
	Sleep       func(context.Context, time.Duration) error
	Logger      *slog.Logger
}

type Tracker struct {
	gqlClient   GQLClient
	httpClient  HTTPClient
	authState   AuthState
	logger      *slog.Logger
	onlineDelay time.Duration
	batchSize   int
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	channels map[int64]*trackedChannel
	sequence uint64
	onChange func(before, after domain.Channel)
	wg       sync.WaitGroup
}

type trackedChannel struct {
	playbackURL         string
	playbackBroadcastID int64
	channel             *domain.Channel
	updatedSeq          uint64 // 当前状态对应的时刻，更早开始的查询不能覆盖它
	eventSeq            uint64 // 最近一次需要复核的事件，更晚开始的查询成功后就不用再复核
	pendingCancel       context.CancelFunc
}

func (c *trackedChannel) stopRecheck() {
	if c.pendingCancel == nil {
		return
	}
	c.pendingCancel()
	c.pendingCancel = nil
	c.channel.PendingStream = false
}

// channelSpec 描述一次查询，StartSeq 用来判断它和状态更新、事件的先后
type channelSpec struct {
	ID          int64
	Login       string
	DisplayName string
	ACLBased    bool
	StartSeq    uint64
}

func (t *Tracker) startQueryLocked(tracked *trackedChannel) channelSpec {
	return channelSpec{
		ID:          tracked.channel.ID,
		Login:       tracked.channel.Login,
		DisplayName: tracked.channel.DisplayName,
		ACLBased:    tracked.channel.ACLBased,
		StartSeq:    t.nextSequenceLocked(),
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
		return nil, fmt.Errorf("watch GQL 客户端不能为空")
	}
	if options.HTTPClient == nil {
		return nil, fmt.Errorf("watch HTTP 客户端不能为空")
	}
	if options.AuthState == nil {
		return nil, fmt.Errorf("watch 认证状态不能为空")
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

	now := options.Clock
	if now == nil {
		now = time.Now
	}

	sleep := options.Sleep
	if sleep == nil {
		sleep = sleepContext
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Tracker{
		gqlClient:   options.GQLClient,
		httpClient:  options.HTTPClient,
		authState:   options.AuthState,
		logger:      logger,
		onlineDelay: onlineDelay,
		batchSize:   batchSize,
		now:         now,
		sleep:       sleep,
		ctx:         ctx,
		cancel:      cancel,
		channels:    make(map[int64]*trackedChannel),
	}, nil
}

// nextSequenceLocked 给查询开始、事件到达和状态更新排出统一的先后顺序
func (t *Tracker) nextSequenceLocked() uint64 {
	t.sequence++
	return t.sequence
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
