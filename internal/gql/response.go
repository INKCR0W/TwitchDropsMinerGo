package gql

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"time"
)

const missingWarningInterval = 20 * time.Minute

var listIndexPattern = regexp.MustCompile(`\.\d+`)

// resolveResponses 把未解决的响应错误转成各条目自己的错误
func (c *Client) resolveResponses(responses []Response, retries int) []BatchResult {
	if index := slices.IndexFunc(responses, isPersistedQueryExpired); index >= 0 {
		c.logger.Error("GQL persisted query hash 已失效，需要更新 internal/gql/registry.go",
			"operation", operationName(responses[index]))
	}

	results := make([]BatchResult, len(responses))
	for index, response := range responses {
		results[index] = BatchResult{Response: response, Err: c.responseError(response, retries)}
	}
	return results
}

func (c *Client) responseError(response Response, retries int) error {
	switch {
	case response.Error != "":
		return &RequestError{
			Operation: operationName(response),
			Message:   fmt.Sprintf("%s: %s", response.Error, response.Message),
		}
	case len(response.Errors) == 0:
		return nil
	default:
		err := newRequestError(response, retries)
		c.warnMissing(err)
		return err
	}
}

func isPersistedQueryExpired(response Response) bool {
	return slices.ContainsFunc(response.Errors, func(responseError ResponseError) bool {
		return responseError.Message == persistedQueryNotFound
	})
}

// warnMissing 告警没有查到的位置，同一处每隔 missingWarningInterval 一次，每分钟的查询遇到长期存在的错误时不会刷屏
func (c *Client) warnMissing(err *RequestError) {
	c.missingMu.Lock()
	defer c.missingMu.Unlock()

	now := time.Now()
	var due []string
	for _, path := range err.Missing {
		place := listIndexPattern.ReplaceAllString(path, ".*")
		key := err.Operation + " " + place
		if !now.Before(c.missingWarnAt[key]) {
			c.missingWarnAt[key] = now.Add(missingWarningInterval)
			due = append(due, place)
		}
	}
	if len(due) > 0 {
		c.logger.Warn("GQL 响应中有部分内容没查到", "operation", err.Operation, "places", due, "error", err)
	}
}

func validateBatchResponses(operations []Operation, responses []Response) error {
	if len(responses) != len(operations) {
		return fmt.Errorf("GQL batch 响应数量不匹配: 请求 %d 个，响应 %d 个", len(operations), len(responses))
	}
	for index := range responses {
		got := operationName(responses[index])
		want := operations[index].OperationName
		if got != "" && want != "" && got != want {
			return fmt.Errorf("GQL batch operationName 不匹配: index=%d want=%q got=%q", index, want, got)
		}
	}

	return nil
}

func operationName(response Response) string {
	if response.Extensions == nil {
		return ""
	}

	value, ok := response.Extensions["operationName"]
	if !ok {
		return ""
	}

	name, _ := value.(string)
	return name
}

func (r *Response) decode(body []byte) error {
	if err := json.Unmarshal(body, r); err != nil {
		return fmt.Errorf("解析 GQL 响应失败: %w", err)
	}

	return nil
}
