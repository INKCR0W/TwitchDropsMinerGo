package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"twitchdropsminergo/internal/httpclient"
)

// ErrValidateUnavailable 表示校验端点暂时没有给出结论，不说明登录是否有效
var ErrValidateUnavailable = errors.New("请求 token validate 失败")

// ErrLoginNotSaved 表示登录有效但没能写进磁盘，原来的登录保持不变，可以用同一登录重试
var ErrLoginNotSaved = errors.New("保存认证 Cookie 失败")

// reachabilityMaxAttempts 容忍一次偶发失败，又能让用户很快看到结果
const reachabilityMaxAttempts = 2

type validateResponse struct {
	ClientID string `json:"client_id"`
	UserID   string `json:"user_id"`
}

func (s *State) ensureDeviceID(ctx context.Context) error {
	headers := s.Headers(HeadersOptions{})
	_, err := s.httpClient.Do(ctx, httpclient.Request{
		Method:  http.MethodGet,
		URL:     s.clientURL.String(),
		Headers: headers,
	})
	if err != nil {
		return fmt.Errorf("获取 device_id 失败: %w", err)
	}

	deviceID := s.cookieValue("unique_id")
	if deviceID == "" {
		return fmt.Errorf("获取 device_id 失败: 响应中缺少 unique_id cookie")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.deviceID = deviceID
	return nil
}

// ensureAuthenticated 复核当前登录或取得新登录，校验端点暂时出错时沿用上次成功的结果
func (s *State) ensureAuthenticated(ctx context.Context) error {
	authenticate := s.ensureDeviceCodeAuthenticated
	if s.clientInfo.ClientID == httpclient.AndroidAppClient.ClientID {
		authenticate = s.ensureBrowserAuthenticated
	}

	err := authenticate(ctx)
	if ctx.Err() != nil || !errors.Is(err, ErrValidateUnavailable) || !s.postponeRevalidation() {
		return err
	}
	s.logger.Warn("复核登录失败，沿用上次的校验结果", "error", err, "retry_in", s.revalidateInterval.String())
	return nil
}

// postponeRevalidation 把复核推迟一个周期，没有可以沿用的校验结果时返回 false
func (s *State) postponeRevalidation() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.revalidateAt.IsZero() {
		return false
	}
	s.revalidateAt = s.now().Add(s.revalidateInterval)
	return true
}

func (s *State) ensureDeviceCodeAuthenticated(ctx context.Context) error {
	var validated validateResponse
	var accessToken string

	for clientMismatchAttempt := 0; clientMismatchAttempt < 2; clientMismatchAttempt++ {
		for invalidTokenAttempt := 0; invalidTokenAttempt < 2; invalidTokenAttempt++ {
			accessToken = s.currentAccessToken()
			if accessToken == "" {
				var err error
				accessToken, err = s.restoreAccessToken(ctx)
				if err != nil {
					return err
				}
			}

			response, statusCode, err := s.validateAccessToken(ctx, accessToken)
			if err != nil {
				return err
			}
			if statusCode == http.StatusUnauthorized {
				s.clearAccessState()
				if err := s.httpClient.CookieJar().ClearDomain(s.clientURL.Hostname()); err != nil {
					return fmt.Errorf("清理失效认证 Cookie 失败: %w", err)
				}
				if err := s.httpClient.CookieJar().Save(); err != nil {
					return fmt.Errorf("保存认证 Cookie 失败: %w", err)
				}
				continue
			}
			if statusCode != http.StatusOK {
				return fmt.Errorf("验证 access token 失败: 状态码 %d", statusCode)
			}

			validated = response
			break
		}

		if validated.ClientID == s.clientInfo.ClientID {
			break
		}
		if validated.ClientID == "" {
			continue
		}

		s.clearAccessState()
		if err := s.httpClient.CookieJar().Clear(); err != nil {
			return fmt.Errorf("清空认证 Cookie 失败: %w", err)
		}
		if err := s.httpClient.CookieJar().Save(); err != nil {
			return fmt.Errorf("保存认证 Cookie 失败: %w", err)
		}
		validated = validateResponse{}
	}

	if validated.ClientID != s.clientInfo.ClientID {
		return fmt.Errorf("验证 access token 失败: client_id 不匹配")
	}
	if strings.TrimSpace(validated.UserID) == "" {
		return fmt.Errorf("验证 access token 失败: 缺少 user_id")
	}

	userID, err := strconv.ParseInt(validated.UserID, 10, 64)
	if err != nil || userID <= 0 {
		return fmt.Errorf("验证 access token 失败: user_id 无效")
	}

	if accessToken == "" {
		return fmt.Errorf("保存认证 Cookie 失败: access token 为空")
	}
	return s.commitLogin(accessToken, userID)
}

// commitLogin 启用校验通过的登录，新登录保存失败时报错并保留原来的 Cookie；复核当前登录时只记警告
func (s *State) commitLogin(accessToken string, userID int64) error {
	if err := s.checkBoundUser(userID); err != nil {
		return err
	}
	previousToken, previousUserID := s.cookieValue("auth-token"), s.cookieValue("persistent")
	s.updatePersistentCookies(accessToken, strconv.FormatInt(userID, 10))
	if err := s.httpClient.CookieJar().Save(); err != nil {
		if accessToken != s.currentAccessToken() {
			s.updatePersistentCookies(previousToken, previousUserID)
			return fmt.Errorf("%w: %w", ErrLoginNotSaved, err)
		}
		s.logger.Warn("复核登录后保存 Cookie 失败，继续使用当前登录", "error", err)
	}
	s.setValidatedLogin(accessToken, userID)
	if s.onAuthenticated != nil {
		s.onAuthenticated()
	}
	return nil
}

func (s *State) restoreAccessToken(ctx context.Context) (string, error) {
	if accessToken := s.cookieValue("auth-token"); accessToken != "" {
		return accessToken, nil
	}

	accessToken, err := s.oauthLogin(ctx)
	if err != nil {
		return "", err
	}

	return accessToken, nil
}

// CheckReachable 确认能连上校验端点，请求不带凭据，通过不说明登录有效
func (s *State) CheckReachable(ctx context.Context) error {
	_, err := s.requestValidate(ctx, httpclient.Request{MaxAttempts: reachabilityMaxAttempts})
	return err
}

func (s *State) validateAccessToken(ctx context.Context, accessToken string) (validateResponse, int, error) {
	headers := make(http.Header)
	headers.Set("Authorization", "OAuth "+accessToken)

	response, err := s.requestValidate(ctx, httpclient.Request{Headers: headers})
	if err != nil {
		return validateResponse{}, 0, err
	}
	if response.StatusCode == http.StatusUnauthorized {
		return validateResponse{}, http.StatusUnauthorized, nil
	}
	if response.StatusCode != http.StatusOK {
		return validateResponse{}, response.StatusCode, nil
	}

	var parsed validateResponse
	if err := response.DecodeJSON(&parsed); err != nil {
		return validateResponse{}, 0, fmt.Errorf("解析 token validate 响应失败: %w", err)
	}

	return parsed, response.StatusCode, nil
}

// requestValidate 请求校验端点，端点没有给出结论时返回 ErrValidateUnavailable
func (s *State) requestValidate(ctx context.Context, request httpclient.Request) (httpclient.Response, error) {
	request.Method, request.URL = http.MethodGet, s.validateEndpoint
	response, err := s.httpClient.Do(ctx, request)
	if err != nil {
		return httpclient.Response{}, fmt.Errorf("%w: %w", ErrValidateUnavailable, err)
	}
	if response.StatusCode == http.StatusTooManyRequests {
		return httpclient.Response{}, fmt.Errorf("%w: 状态码 %d", ErrValidateUnavailable, response.StatusCode)
	}
	return response, nil
}

func (s *State) currentAccessToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.accessToken
}

func (s *State) clearAccessState() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.accessToken = ""
	s.userID = 0
	s.revalidateAt = time.Time{}
}

func (s *State) setValidatedLogin(accessToken string, userID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.accessToken = accessToken
	s.userID = userID
	s.revalidateAt = s.now().Add(s.revalidateInterval)
}

func (s *State) cookieValue(name string) string {
	cookies := s.httpClient.CookieJar().Cookies(s.clientURL)
	for _, cookie := range cookies {
		if cookie == nil || cookie.Name != name {
			continue
		}
		return cookie.Value
	}

	return ""
}

// updatePersistentCookies 更新登录 Cookie，值为空时删除
func (s *State) updatePersistentCookies(accessToken string, userID string) {
	cookies := []*http.Cookie{
		{Name: "auth-token", Value: accessToken, Path: "/"},
		{Name: "persistent", Value: userID, Path: "/"},
	}
	for _, cookie := range cookies {
		if cookie.Value == "" {
			cookie.MaxAge = -1
		}
	}
	s.httpClient.CookieJar().SetCookies(s.clientURL, cookies)
}
