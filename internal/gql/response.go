package gql

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"twitchdropsminergo/internal/i18n"
)

const missingWarningInterval = 20 * time.Minute

var listIndexPattern = regexp.MustCompile(`\.\d+`)

// resolveResponses 把未解决的响应错误转成各条目自己的错误
func (c *Client) resolveResponses(responses []Response, retries int) []BatchResult {
	if index := slices.IndexFunc(responses, isPersistedQueryExpired); index >= 0 {
		c.logger.Error("gql.persisted_query_expired",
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
		c.logger.Warn("gql.response_incomplete", "operation", err.Operation, "places", due, "error", err)
	}
}

func validateBatchResponses(operations []Operation, responses []Response) error {
	if len(responses) != len(operations) {
		return i18n.Error("gql.batch_count_mismatch", "requested", len(operations), "received", len(responses))
	}
	for index := range responses {
		got := operationName(responses[index])
		want := operations[index].OperationName
		if got != "" && want != "" && got != want {
			return i18n.Error("gql.batch_operation_mismatch", "index", index, "want", strconv.Quote(want), "got", strconv.Quote(got))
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
		return i18n.Error("gql.decode_response_failed", "error", err)
	}

	return nil
}
