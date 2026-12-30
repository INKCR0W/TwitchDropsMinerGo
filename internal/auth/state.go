package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/i18n"
)

const (
	defaultValidateEndpoint   = "https://id.twitch.tv/oauth2/validate"
	sessionIDLength           = 16
	defaultRevalidateInterval = time.Hour
)

type Snapshot struct {
	UserID      int64
	AccessToken string
}

type Options struct {
	Logger             *slog.Logger
	HTTPClient         *httpclient.Client
	ClientInfo         httpclient.ClientInfo
	ValidateEndpoint   string
	Clock              func() time.Time
	SessionIDGenerator func() (string, error)
	RevalidateInterval time.Duration
}

type State struct {
	logger             *slog.Logger
	httpClient         *httpclient.Client
	clientInfo         httpclient.ClientInfo
	clientURL          *url.URL
	validateEndpoint   string
	now                func() time.Time
	generateSession    func() (string, error)
	revalidateInterval time.Duration

	validateMu   contextMutex
	mu           sync.Mutex
	userID       int64
	deviceID     string
	sessionID    string
	accessToken  string
	revalidateAt time.Time // 下一次复核的时间，零值表示没有可沿用的校验结果
}

func New(options Options) (*State, error) {
	if options.HTTPClient == nil {
		return nil, i18n.Error("auth.http_client_required")
	}

	clientInfo := options.ClientInfo
	if clientInfo == (httpclient.ClientInfo{}) {
		clientInfo = httpclient.AndroidAppClient
	}
	if strings.TrimSpace(clientInfo.ClientURL) == "" {
		return nil, i18n.Error("auth.client_url_required")
	}
	clientURL, err := url.Parse(clientInfo.ClientURL)
	if err != nil {
		return nil, i18n.Error("auth.parse_client_url_failed", "error", err)
	}
	if clientURL.Scheme == "" || clientURL.Host == "" {
		return nil, i18n.Error("auth.client_url_incomplete")
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	now := options.Clock
	if now == nil {
		now = time.Now
	}

	generateSession := options.SessionIDGenerator
	if generateSession == nil {
		generateSession = generateSessionID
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
		validateEndpoint:   validateEndpoint,
		now:                now,
		generateSession:    generateSession,
		revalidateInterval: revalidateInterval,
	}, nil
}

func (s *State) Validate(ctx context.Context) error {
	if s == nil {
		return i18n.Error("auth.state_uninitialized")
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
			return i18n.Error("auth.generate_session_id_failed", "error", err)
		}
		if sessionID == "" {
			s.mu.Unlock()
			return i18n.Error("auth.session_id_empty")
		}
		s.sessionID = sessionID
	}

	hasDevice := s.deviceID != ""
	alreadyAuthenticated := s.now().Before(s.revalidateAt)
	s.mu.Unlock()

	if !alreadyAuthenticated {
		if err := s.ensureAuthenticated(ctx); err != nil {
			return err
		}
	}
	if !hasDevice {
		return s.ensureDeviceID(ctx)
	}
	return nil
}

func (s *State) Snapshot() Snapshot {
	if s == nil {
		return Snapshot{}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return Snapshot{
		UserID:      s.userID,
		AccessToken: s.accessToken,
	}
}

// Invalidate 让下一次 Validate 重新校验当前登录且不沿用上次的结果，登录信息保持不变，校验正在进行时以那次的结果为准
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

func generateSessionID() (string, error) {
	bytes := make([]byte, sessionIDLength/2)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}

	return hex.EncodeToString(bytes), nil
}
