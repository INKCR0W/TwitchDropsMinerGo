package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/i18n"
)

var ErrLoginRequired = i18n.Error("auth.login_required")

// ErrValidateUnavailable 表示校验端点暂时没有给出结论，不说明登录是否有效
var ErrValidateUnavailable = i18n.Error("auth.validate_unavailable")

// ErrLoginNotSaved 表示登录有效但没能写进磁盘，原来的登录保持不变，可以用同一登录重试
var ErrLoginNotSaved = i18n.Error("auth.save_cookies_failed")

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
		return i18n.Error("auth.device_id_request_failed", "error", err)
	}

	deviceID := s.cookieValue("unique_id")
	if deviceID == "" {
		return i18n.Error("auth.device_id_cookie_missing")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.deviceID = deviceID
	return nil
}

// ensureAuthenticated 复核当前登录，校验端点暂时出错时沿用上次成功的结果
func (s *State) ensureAuthenticated(ctx context.Context) error {
	err := s.validateSavedLogin(ctx)
	if ctx.Err() != nil || !errors.Is(err, ErrValidateUnavailable) || !s.postponeRevalidation() {
		return err
	}
	s.logger.Warn("auth.revalidation_postponed", "error", err, "retry_in", s.revalidateInterval.String())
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

// Login 校验新登录并保存，成功前不改动原来的登录
func (s *State) Login(ctx context.Context, accessToken string) error {
	if err := s.validateMu.Lock(ctx); err != nil {
		return err
	}
	defer s.validateMu.Unlock()
	validated, status, err := s.validateAccessToken(ctx, accessToken)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return i18n.Error("auth.login_rejected", "status", status)
	}
	userID, err := validatedUserID(validated, s.clientInfo.ClientID)
	if err != nil {
		return err
	}

	previousToken, previousUserID := s.cookieValue("auth-token"), s.cookieValue("persistent")
	s.updatePersistentCookies(accessToken, strconv.FormatInt(userID, 10))
	if err := s.httpClient.CookieJar().Save(); err != nil {
		s.updatePersistentCookies(previousToken, previousUserID)
		return fmt.Errorf("%w: %w", ErrLoginNotSaved, err)
	}
	s.setValidatedLogin(accessToken, userID)
	return nil
}

func (s *State) validateSavedLogin(ctx context.Context) error {
	token := s.currentAccessToken()
	if token == "" {
		token = s.cookieValue("auth-token")
	}
	if token == "" {
		return ErrLoginRequired
	}
	response, status, err := s.validateAccessToken(ctx, token)
	if err != nil {
		return err
	}
	if status == http.StatusUnauthorized {
		s.clearAccessState()
		return ErrLoginRequired
	}
	if status != http.StatusOK {
		return i18n.Error("auth.token_check_failed_status", "status", status)
	}
	userID, err := validatedUserID(response, s.clientInfo.ClientID)
	if err != nil {
		s.clearAccessState()
		return i18n.Error("auth.login_required_because", "error", ErrLoginRequired, "reason", err.Error())
	}
	s.setValidatedLogin(token, userID)
	return nil
}

func validatedUserID(response validateResponse, clientID string) (int64, error) {
	if response.ClientID != clientID {
		return 0, i18n.Error("auth.token_client_id_mismatch")
	}
	userID, err := strconv.ParseInt(response.UserID, 10, 64)
	if err != nil || userID <= 0 {
		return 0, i18n.Error("auth.token_user_id_invalid")
	}
	return userID, nil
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
		return validateResponse{}, 0, i18n.Error("auth.parse_validate_response_failed", "error", err)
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
		return httpclient.Response{}, i18n.Error("auth.validate_unavailable_status", "error", ErrValidateUnavailable, "status", response.StatusCode)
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
