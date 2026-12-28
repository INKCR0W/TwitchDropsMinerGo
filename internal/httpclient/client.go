package httpclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"twitchdropsminergo/internal/config"
)

var ErrRequestInvalid = errors.New("请求已失效")

const DefaultMaxAttempts = 5

type ClientInfo struct {
	ClientURL string
	ClientID  string
	UserAgent string
}

var AndroidAppClient = ClientInfo{
	ClientURL: "https://www.twitch.tv",
	ClientID:  "kd1unb4b3q4t58fwlpcbzcbnm76a8fp",
	UserAgent: "Dalvik/2.1.0 (Linux; U; Android 16; SM-S911B Build/TP1A.220624.014) tv.twitch.android.app/25.3.0/2503006",
}

// TV 客户端支持设备码授权；Android 客户端使用内嵌网页登录
var TVAppClient = ClientInfo{
	ClientURL: "https://www.twitch.tv",
	ClientID:  "ue6666qo983tsx6so1t0vnawi233wa",
	UserAgent: "Mozilla/5.0 (Linux; Android 9; SHIELD Android TV) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/138.0 Safari/537.36",
}

type Options struct {
	Logger      *slog.Logger
	Settings    config.Settings
	CookiesPath string
	ClientInfo  ClientInfo
	Backoff     BackoffConfig
	Clock       func() time.Time
	Sleep       func(context.Context, time.Duration) error
	MaxAttempts int
}

type Client struct {
	logger         *slog.Logger
	httpClient     *http.Client
	jar            *PersistentJar
	info           ClientInfo
	connectTimeout time.Duration
	requestTimeout time.Duration
	backoff        BackoffConfig
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
	maxAttempts    int
}

type Request struct {
	Method          string
	URL             string
	Headers         http.Header
	Body            []byte
	InvalidateAfter time.Time
	MaxAttempts     int // 0 表示使用客户端的默认次数
}

func New(options Options) (*Client, error) {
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

	info := options.ClientInfo
	if info == (ClientInfo{}) {
		info = AndroidAppClient
	}

	backoff := options.Backoff
	if backoff == (BackoffConfig{}) {
		backoff = DefaultBackoffConfig()
	}
	if _, err := NewExponentialBackoff(backoff); err != nil {
		return nil, err
	}

	maxAttempts := options.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}

	quality := clampConnectionQuality(options.Settings.ConnectionQuality)
	connectTimeout := time.Duration(5*quality) * time.Second
	requestTimeout := time.Duration(10*quality) * time.Second

	proxyURL, err := config.ParseProxyURL(options.Settings.Proxy)
	if err != nil {
		return nil, err
	}

	jar, err := NewPersistentJar(options.CookiesPath, logger)
	if err != nil {
		return nil, err
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   connectTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.MaxIdleConns = 50
	transport.MaxIdleConnsPerHost = 50
	transport.MaxConnsPerHost = 50
	// 连接静默断开时没有任何通知，只能靠 ping 发现；两项之和须小于 requestTimeout，重试才能换到新连接
	transport.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: requestTimeout / 4,
		PingTimeout:     requestTimeout / 2,
	}

	if proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
	}

	httpClient := &http.Client{
		Timeout:   requestTimeout,
		Transport: transport,
		Jar:       jar,
	}

	return &Client{
		logger:         logger,
		httpClient:     httpClient,
		jar:            jar,
		info:           info,
		connectTimeout: connectTimeout,
		requestTimeout: requestTimeout,
		backoff:        backoff,
		now:            now,
		sleep:          sleep,
		maxAttempts:    maxAttempts,
	}, nil
}

func (c *Client) Close() error {
	if c == nil {
		return nil
	}

	if transport, ok := c.httpClient.Transport.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}

	return c.jar.Save()
}

func (c *Client) Do(ctx context.Context, request Request) (Response, error) {
	if c == nil {
		return Response{}, fmt.Errorf("HTTP 客户端未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	method := strings.ToUpper(strings.TrimSpace(request.Method))
	if method == "" {
		method = http.MethodGet
	}

	headers := request.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	if headers.Get("User-Agent") == "" && c.info.UserAgent != "" {
		headers.Set("User-Agent", c.info.UserAgent)
	}

	backoff, err := NewExponentialBackoff(c.backoff)
	if err != nil {
		return Response{}, err
	}

	maxAttempts := request.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = c.maxAttempts
	}

	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return Response{}, err
		}
		if c.shouldInvalidate(request.InvalidateAfter) {
			return Response{}, ErrRequestInvalid
		}

		httpRequest, err := http.NewRequestWithContext(ctx, method, request.URL, bytes.NewReader(request.Body))
		if err != nil {
			return Response{}, fmt.Errorf("创建请求失败: %w", err)
		}
		httpRequest.Header = headers.Clone()

		response, err := c.send(httpRequest)
		if err == nil && response.StatusCode < 500 {
			return response, nil
		}
		// 单次请求超时也满足 errors.Is(err, context.DeadlineExceeded)，只有 ctx 能说明是调用方结束
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Response{}, ctxErr
		}
		if isCertificateError(err) {
			return Response{}, fmt.Errorf("请求失败: %w", err)
		}
		if attempt >= maxAttempts {
			if err == nil {
				err = fmt.Errorf("状态码 %d", response.StatusCode)
			}
			return Response{}, fmt.Errorf("HTTP 请求达到最大重试次数 %d: %w", maxAttempts, err)
		}

		delay := backoff.Next()
		c.logRetry(method, request.URL, attempt, delay, response.StatusCode, err)
		if err := c.sleep(ctx, delay); err != nil {
			return Response{}, err
		}
	}
}

func (c *Client) CookieJar() *PersistentJar {
	if c == nil {
		return nil
	}

	return c.jar
}

func (c *Client) ConnectTimeout() time.Duration {
	if c == nil {
		return 0
	}

	return c.connectTimeout
}

func (c *Client) RequestTimeout() time.Duration {
	if c == nil {
		return 0
	}

	return c.requestTimeout
}

func clampConnectionQuality(value int) int {
	switch {
	case value < 1:
		return 1
	case value > 6:
		return 6
	default:
		return value
	}
}
