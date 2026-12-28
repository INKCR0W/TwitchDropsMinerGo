package gql

import (
	"encoding/json"
	"fmt"
	"slices"
)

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
	case hasOnlyNonFatalErrors(response):
		c.logger.Warn("GQL 响应带 failed integrity check，已容忍并返回部分数据",
			"operation", operationName(response))
		return nil
	case len(response.Errors) == 0:
		return nil
	default:
		return newRequestError(response, retries)
	}
}

func isPersistedQueryExpired(response Response) bool {
	return slices.ContainsFunc(response.Errors, func(responseError ResponseError) bool {
		return responseError.Message == persistedQueryNotFound
	})
}

func hasOnlyNonFatalErrors(response Response) bool {
	if response.Data == nil || len(response.Errors) == 0 {
		return false
	}

	for _, responseError := range response.Errors {
		if responseError.Message != "failed integrity check" {
			return false
		}
	}
	return true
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
