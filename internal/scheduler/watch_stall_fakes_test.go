package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/inventory"
)

const channelStalledLog = "scheduler.channel_stalled"

var (
	errNetwork = errors.New("网络不可用")
	always     = outage{to: 1000 * time.Hour}
)

// idleSession 是没有计进度时进度查询的应答，生产上几乎都是没有会话
type idleSession int

const (
	noSession idleSession = iota
	unusableDrop
	sameMinutes
)

// statusFunc 返回频道此刻的状态码
type statusFunc func(channelID int64, elapsed time.Duration) int

// stallBackend 在 channelBackend 上按心跳累计观看时长，可以让某段时间不计进度，或让某类请求出错
type stallBackend struct {
	channelBackend
	settings         config.Settings
	uncounted        map[int64]outage  // 频道能播放但不计进度
	frozen           map[string]outage // 活动换哪个频道都不计进度
	idleSession      idleSession
	usherStatus      statusFunc                                                           // 播放接口，nil 表示正常
	chunkStatus      statusFunc                                                           // 视频分片，nil 表示正常
	playbackFault    func(channelID int64, elapsed time.Duration) (status int, err error) // 影响全部播放请求，nil 表示正常
	disconnected     outage                                                               // 所有请求都失败
	sessionOutage    outage                                                               // 进度查询
	tokenOutage      outage                                                               // 播放凭据
	refreshOutage    outage                                                               // 库存刷新
	refreshDelay     time.Duration                                                        // 库存数据取自请求开始时
	incomplete       []string                                                             // incompleteOutage 期间没查全的活动
	incompleteOutage outage
	pushes           bool // 推送分钟增长
	chain            dropChain
	clockJump        clockJump

	watched map[string]time.Duration
	claimed map[string]int
}

// clockJump 让系统时钟在 at 时往前跳 by，等待用的计时器不受影响，休眠恢复后也是这样
type clockJump struct {
	at, by time.Duration
}

func (b *stallBackend) start(t *testing.T) *Scheduler {
	t.Helper()
	b.startedAt = time.Now()
	b.logs = &logBuffer{}
	b.pubsub = &fakePubSub{}
	b.heartbeats = make(map[int64][]time.Duration)
	b.watched = make(map[string]time.Duration)
	b.claimed = make(map[string]int)
	b.chain = dropChain{count: max(b.chain.count, 1), minutes: cmp.Or(b.chain.minutes, 1440)}
	b.settings.PriorityMode = cmp.Or(b.settings.PriorityMode, config.EndingSoonest)
	b.settings.ConnectionQuality = 1
	return startScheduler(t, newTestScheduler(t, testSchedulerOptions{
		logger:         b.logs.logger(),
		settings:       b.settings,
		refresher:      b,
		tracker:        newWatchTracker(t, b, stallPlayback{b, t}),
		pubsub:         b.pubsub,
		gqlClient:      b,
		rewardProgress: &fakeRewardProgressStore{},
		now:            b.now,
	}))
}

func (b *stallBackend) now() time.Time {
	if b.clockJump.by > 0 && b.elapsed() >= b.clockJump.at {
		return time.Now().Add(b.clockJump.by)
	}
	return time.Now()
}

// campaignOn 返回此刻在频道上计时的普通活动，没有时返回空
func (b *stallBackend) campaignOn(channelID int64) string {
	b.mu.Lock()
	channel := b.channels[channelID]
	b.mu.Unlock()
	for _, spec := range b.activeCampaigns() {
		eligible := !channel.dropsDisabled
		if len(spec.AllowedChannels) > 0 {
			eligible = slices.ContainsFunc(spec.AllowedChannels, func(allowed domain.Channel) bool { return allowed.ID == channelID })
		}
		if _, _, unlocked := b.currentDrop(spec.ID); unlocked && eligible && !spec.IsRewardCampaign && spec.Game == channel.game {
			return spec.ID
		}
	}
	return ""
}

// counts 判断此刻在频道上观看是否给活动计进度
func (b *stallBackend) counts(channelID int64, campaignID string, elapsed time.Duration) bool {
	return campaignID != "" && !b.uncounted[channelID].activeAt(elapsed) && !b.frozen[campaignID].activeAt(elapsed)
}

func (b *stallBackend) minutes(campaignID string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return int(b.watched[campaignID].Minutes())
}

func (b *stallBackend) switches() int {
	return strings.Count(b.logs.String(), "scheduler.watching_channel_changed")
}

func (b *stallBackend) refreshes() int {
	return strings.Count(b.logs.String(), "scheduler.inventory_refresh_started")
}

func (b *stallBackend) Refresh(ctx context.Context, _ inventory.RefreshOptions) (inventory.Snapshot, error) {
	if elapsed := b.elapsed(); b.disconnected.activeAt(elapsed) || b.refreshOutage.activeAt(elapsed) {
		return inventory.Snapshot{}, errNetwork
	}
	campaigns := make([]*domain.DropsCampaign, 0)
	for _, spec := range b.activeCampaigns() {
		if !spec.IsRewardCampaign {
			spec.Drops = b.dropSpecs(spec)
		}
		campaign, err := domain.NewCampaign(spec)
		if err != nil {
			return inventory.Snapshot{}, err
		}
		campaigns = append(campaigns, campaign)
	}
	var incomplete []string
	if b.incompleteOutage.activeAt(b.elapsed()) {
		incomplete = b.incomplete
		campaigns = slices.DeleteFunc(campaigns, func(campaign *domain.DropsCampaign) bool { return slices.Contains(incomplete, campaign.ID) })
	}
	snapshot := snapshotFromCampaigns(campaigns...)
	snapshot.Incomplete = incomplete
	return snapshot, sleepContext(ctx, b.refreshDelay)
}

func (b *stallBackend) DoBatch(ctx context.Context, operations []gql.Operation) ([]gql.BatchResult, error) {
	if b.disconnected.activeAt(b.elapsed()) {
		return nil, errNetwork
	}
	return b.channelBackend.DoBatch(ctx, operations)
}

func (b *stallBackend) Do(ctx context.Context, operation gql.Operation) (gql.Response, error) {
	elapsed := b.elapsed()
	switch {
	case b.disconnected.activeAt(elapsed):
		return gql.Response{}, errNetwork
	case operation.OperationName == "PlaybackAccessToken" && b.tokenOutage.activeAt(elapsed):
		return gql.Response{}, errOutage
	case operation.OperationName == "DropsPage_ClaimDropRewards":
		return b.claim(operation), nil
	case operation.OperationName != "DropCurrentSessionContext":
		return b.channelBackend.Do(ctx, operation)
	case b.sessionOutage.activeAt(elapsed):
		return gql.Response{}, errOutage
	}

	channelID, _ := strconv.ParseInt(operation.Variables["channelID"].(string), 10, 64)
	if err := sleepContext(ctx, singleQueryDuration); err != nil {
		return gql.Response{}, err
	}
	campaignID := b.campaignOn(channelID)
	dropID, minutes, unlocked := b.currentDrop(campaignID)
	counts := b.counts(channelID, campaignID, elapsed)
	switch {
	case !unlocked || (b.idleSession == noSession && !counts):
		return gql.Response{Data: map[string]any{"currentUser": map[string]any{"dropCurrentSession": nil}}}, nil
	case b.idleSession == unusableDrop && !counts:
		return currentDropResponse("unlinked-drop", 7), nil
	}
	return currentDropResponse(dropID, minutes), nil
}

// stallPlayback 提供播放列表，成功的心跳计 20 秒观看时长
type stallPlayback struct {
	*stallBackend
	t *testing.T
}

func (p stallPlayback) Do(ctx context.Context, request httpclient.Request) (httpclient.Response, error) {
	name := request.URL[strings.LastIndex(request.URL, "/")+1:]
	channelID, _ := strconv.ParseInt(name[:strings.Index(name, ".")], 10, 64)
	elapsed := p.elapsed()
	if p.disconnected.activeAt(elapsed) {
		return httpclient.Response{}, errNetwork
	}
	if p.playbackFault != nil {
		if status, err := p.playbackFault(channelID, elapsed); err != nil || status != http.StatusOK {
			return httpclient.Response{StatusCode: status}, err
		}
	}
	status := p.usherStatus
	if request.Method == http.MethodHead {
		status = p.chunkStatus
	}
	if status != nil && status(channelID, elapsed) != http.StatusOK {
		return httpclient.Response{StatusCode: status(channelID, elapsed)}, nil
	}

	response, err := playbackServer{&p.channelBackend}.Do(ctx, request)
	if err == nil && request.Method == http.MethodHead && response.StatusCode == http.StatusOK {
		p.countHeartbeat(channelID, elapsed)
	}
	return response, err
}

func (p stallPlayback) countHeartbeat(channelID int64, elapsed time.Duration) {
	campaignID := p.campaignOn(channelID)
	if !p.counts(channelID, campaignID, elapsed) {
		return
	}
	_, before, _ := p.currentDrop(campaignID)
	p.mu.Lock()
	p.watched[campaignID] += DefaultWatchInterval
	p.mu.Unlock()
	if dropID, minutes, unlocked := p.currentDrop(campaignID); p.pushes && unlocked && minutes > before {
		p.pubsub.push(p.t, "user-drop-events.1", fmt.Sprintf(
			`{"type":"drop-progress","data":{"drop_id":"%s","current_progress_min":%d,"required_progress_min":%d}}`, dropID, minutes, p.chain.minutes))
	}
}
