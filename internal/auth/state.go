package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"twitchdropsminergo/internal/httpclient"
)

const (
	defaultDeviceEndpoint     = "https://id.twitch.tv/oauth2/device"
	defaultTokenEndpoint      = "https://id.twitch.tv/oauth2/token"
	defaultValidateEndpoint   = "https://id.twitch.tv/oauth2/validate"
	sessionIDLength           = 16
	defaultRevalidateInterval = time.Hour
)

type Snapshot struct {
	UserID        int64
	DeviceID      string
	SessionID     string
	AccessToken   string
	ClientVersion string
}

type Options struct {
	Logger               *slog.Logger
	HTTPClient           *httpclient.Client
	ClientInfo           httpclient.ClientInfo
	DeviceEndpoint       string
	TokenEndpoint        string
	ValidateEndpoint     string
	Clock                func() time.Time
	Sleep                func(context.Context, time.Duration) error
	SessionIDGenerator   func() (string, error)
	DeviceCodeHandler    DeviceCodeHandler
	AuthenticatedHandler func()
	RevalidateInterval   time.Duration
}

type State struct {
	logger             *slog.Logger
	httpClient         *httpclient.Client
	clientInfo         httpclient.ClientInfo
	clientURL          *url.URL
	deviceEndpoint     string
	tokenEndpoint      string
	validateEndpoint   string
	now                func() time.Time
	sleep              func(context.Context, time.Duration) error
	generateSession    func() (string, error)
	onDeviceCode       DeviceCodeHandler
	onAuthenticated    func()
	revalidateInterval time.Duration

	validateMu    ContextMutex
	mu            sync.Mutex
	userID        int64
	boundUserID   int64
	deviceID      string
	sessionID     string
	accessToken   string
	clientVersion string
	revalidateAt  time.Time // 下一次复核的时间，零值表示没有可沿用的校验结果
}

func New(options Options) (*State, error) {
	if options.HTTPClient == nil {
		return nil, fmt.Errorf("认证 HTTP 客户端不能为空")
	}

	clientInfo := options.ClientInfo
	if clientInfo == (httpclient.ClientInfo{}) {
		clientInfo = httpclient.AndroidAppClient
	}
	if strings.TrimSpace(clientInfo.ClientURL) == "" {
		return nil, fmt.Errorf("认证客户端 URL 不能为空")
	}
	clientURL, err := url.Parse(clientInfo.ClientURL)
	if err != nil {
		return nil, fmt.Errorf("解析认证客户端 URL 失败: %w", err)
	}
	if clientURL.Scheme == "" || clientURL.Host == "" {
		return nil, fmt.Errorf("认证客户端 URL 必须包含协议和主机")
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	now := options.Clock
	if now == nil {
		now = time.Now
	}

	sleep := options.Sleep
	if sleep == nil {
		sleep = sleepContext
	}

	generateSession := options.SessionIDGenerator
	if generateSession == nil {
		generateSession = generateSessionID
	}

	deviceEndpoint := strings.TrimSpace(options.DeviceEndpoint)
	if deviceEndpoint == "" {
		deviceEndpoint = defaultDeviceEndpoint
	}

	tokenEndpoint := strings.TrimSpace(options.TokenEndpoint)
	if tokenEndpoint == "" {
		tokenEndpoint = defaultTokenEndpoint
	}

	validateEndpoint := strings.TrimSpace(options.ValidateEndpoint)
	if validateEndpoint == "" {
		validateEndpoint = defaultValidateEndpoint
	}

	revalidateInterval := options.RevalidateInterval
	if revalidateInterval <= 0 {
		revalidateInterval = defaultRevalidateInterval
	}

	return &State{
		logger:             logger,
		httpClient:         options.HTTPClient,
		clientInfo:         clientInfo,
		clientURL:          clientURL,
		deviceEndpoint:     deviceEndpoint,
		tokenEndpoint:      tokenEndpoint,
		validateEndpoint:   validateEndpoint,
		now:                now,
		sleep:              sleep,
		generateSession:    generateSession,
		onDeviceCode:       options.DeviceCodeHandler,
		onAuthenticated:    options.AuthenticatedHandler,
		revalidateInterval: revalidateInterval,
	}, nil
}

func (s *State) Validate(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("认证状态未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if err := s.validateMu.Lock(ctx); err != nil {
		return err
	}
	defer s.validateMu.Unlock()

	s.mu.Lock()
	if s.sessionID == "" {
		sessionID, err := s.generateSession()
		if err != nil {
			s.mu.Unlock()
			return fmt.Errorf("生成 session_id 失败: %w", err)
		}
		if sessionID == "" {
			s.mu.Unlock()
			return fmt.Errorf("生成 session_id 失败: 结果为空")
		}
		s.sessionID = sessionID
	}

	hasDevice := s.deviceID != ""
	alreadyAuthenticated := s.now().Before(s.revalidateAt)
	s.mu.Unlock()

	if s.clientInfo.ClientID == httpclient.AndroidAppClient.ClientID && !alreadyAuthenticated {
		if err := s.ensureAuthenticated(ctx); err != nil {
			return err
		}
		alreadyAuthenticated = true
	}
	if !hasDevice {
		if err := s.ensureDeviceID(ctx); err != nil {
			return err
		}
	}

	if alreadyAuthenticated {
		return nil
	}

	return s.ensureAuthenticated(ctx)
}

func (s *State) Snapshot() Snapshot {
	if s == nil {
		return Snapshot{}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return Snapshot{
		UserID:        s.userID,
		DeviceID:      s.deviceID,
		SessionID:     s.sessionID,
		AccessToken:   s.accessToken,
		ClientVersion: s.clientVersion,
	}
}

// Invalidate 让下一次 Validate 重新校验当前登录且不沿用上次的结果，登录信息和绑定的账号保持不变，校验正在进行时以那次的结果为准
func (s *State) Invalidate() {
	if s == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.revalidateAt = time.Time{}
}

// RequestRevalidation 让下一次 Validate 复核当前登录，校验端点暂时出错时仍可沿用上次的结果
func (s *State) RequestRevalidation() {
	if s == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.revalidateAt.IsZero() {
		s.revalidateAt = s.now()
	}
}

func (s *State) Clear() {
	if s == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.userID = 0
	s.deviceID = ""
	s.sessionID = ""
	s.accessToken = ""
	s.clientVersion = ""
	s.revalidateAt = time.Time{}
}

func generateSessionID() (string, error) {
	bytes := make([]byte, sessionIDLength/2)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}

	return hex.EncodeToString(bytes), nil
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
