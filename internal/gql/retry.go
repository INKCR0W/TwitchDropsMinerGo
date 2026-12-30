package gql

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"twitchdropsminergo/internal/httpclient"
)

const persistedQueryNotFound = "PersistedQueryNotFound"

func DefaultBackoffConfig() httpclient.BackoffConfig {
	config := httpclient.DefaultBackoffConfig()
	config.Maximum = defaultBackoffMax
	return config
}

// send 发送一次请求，收到 401 时重新认证并再发一次
func (c *Client) send(ctx context.Context, body []byte) (httpclient.Response, error) {
	for reauthorized := false; ; reauthorized = true {
		if err := c.limiter.Wait(ctx); err != nil {
			return httpclient.Response{}, err
		}
		headers, err := c.buildHeaders(ctx)
		if err != nil {
			return httpclient.Response{}, err
		}

		response, err := c.httpClient.Do(ctx, httpclient.Request{
			Method:  http.MethodPost,
			URL:     c.endpoint,
			Headers: headers,
			Body:    body,
		})
		if err != nil || response.StatusCode != http.StatusUnauthorized || reauthorized || c.onUnauthorized == nil {
			return response, err
		}
		c.logger.Warn("gql.unauthorized_retrying")
		c.onUnauthorized()
	}
}

func retryAfterDelay(header http.Header) time.Duration {
	value := header.Get("Retry-After")
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

// retryCause 返回需要重发整个请求的错误，没有时返回 nil
func retryCause(responses []Response, allowSingleRetry bool) *ResponseError {
	for _, response := range responses {
		for index := range response.Errors {
			responseError := &response.Errors[index]
			switch responseError.Message {
			case "service timeout", "request cancelled", "service unavailable", "context deadline exceeded":
				return responseError
			default:
				if allowSingleRetry && responseError.retriesOnce() {
					return responseError
				}
			}
		}
	}
	return nil
}

func (e ResponseError) retriesOnce() bool {
	return e.Message == "service error" || e.Message == persistedQueryNotFound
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
