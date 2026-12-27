package httpclient

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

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

func (c *Client) shouldInvalidate(invalidateAfter time.Time) bool {
	if invalidateAfter.IsZero() {
		return false
	}

	return !c.now().UTC().Add(c.requestTimeout).Before(invalidateAfter.UTC())
}

// send 完成一次尝试：发出请求并读完响应体
func (c *Client) send(httpRequest *http.Request) (Response, error) {
	httpResponse, err := c.httpClient.Do(httpRequest)
	if err != nil {
		// 播放列表 URL 带有签名凭据，网络错误也不能将查询参数写入日志
		var urlError *url.Error
		if errors.As(err, &urlError) {
			redacted := *urlError
			redacted.URL = sanitizeURL(urlError.URL)
			err = &redacted
		}
		return Response{}, err
	}
	defer func() {
		_ = httpResponse.Body.Close()
	}()

	body, err := io.ReadAll(httpResponse.Body)
	if err != nil {
		return Response{}, err
	}

	return Response{
		StatusCode: httpResponse.StatusCode,
		Header:     httpResponse.Header.Clone(),
		Body:       body,
	}, nil
}

func isCertificateError(err error) bool {
	var certificateInvalidError x509.CertificateInvalidError
	var hostnameError x509.HostnameError
	var unknownAuthorityError x509.UnknownAuthorityError
	return errors.As(err, &certificateInvalidError) ||
		errors.As(err, &hostnameError) ||
		errors.As(err, &unknownAuthorityError)
}

func (c *Client) logRetry(method string, rawURL string, attempt int, delay time.Duration, statusCode int, err error) {
	if c == nil || c.logger == nil {
		return
	}

	attrs := []any{
		"method", method,
		"url", sanitizeURL(rawURL),
		"attempt", attempt,
		"retry_in", delay.String(),
	}
	if statusCode > 0 {
		attrs = append(attrs, "status_code", statusCode)
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}

	c.logger.Warn("HTTP 请求失败，准备退避重试", attrs...)
}

func sanitizeURL(rawURL string) string {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if parsedURL.Scheme == "" || parsedURL.Host == "" {
		return rawURL
	}

	sanitized := parsedURL.Scheme + "://" + parsedURL.Host + parsedURL.EscapedPath()
	if sanitized == "" {
		return rawURL
	}
	return sanitized
}
