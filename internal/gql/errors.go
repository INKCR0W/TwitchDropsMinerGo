package gql

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"twitchdropsminergo/internal/i18n"
)

// RequestError 表示 Twitch 返回的错误，随它返回的 Response 仍带有查到的数据，能否使用由 IsMissing 或 IsIncomplete 判断
type RequestError struct {
	Operation string
	Message   string
	// Missing 是数据中因出错而为 null 的位置，例如 currentUser.dropCampaigns.21，为空时全部数据不可用
	Missing []string
}

func (e *RequestError) Error() string {
	if e == nil {
		return ""
	}
	if e.Operation != "" {
		return fmt.Sprintf("%s: %s", e.Operation, e.Message)
	}

	return e.Message
}

// IsMissing 判断 paths 中是否有值因 err 没有查到，值内部的缺失不算。路径中的 * 匹配任意一段
func IsMissing(err error, paths ...string) bool {
	return matchMissing(err, paths, func(missing, path string) bool {
		return isWithin(path, missing)
	})
}

// IsIncomplete 判断 paths 中是否有值因 err 没有查到或内部有缺失。路径中的 * 匹配任意一段
func IsIncomplete(err error, paths ...string) bool {
	return matchMissing(err, paths, func(missing, path string) bool {
		return isWithin(path, missing) || isWithin(missing, path)
	})
}

func matchMissing(err error, paths []string, matches func(missing, path string) bool) bool {
	if err == nil {
		return false
	}
	var requestError *RequestError
	if !errors.As(err, &requestError) || len(requestError.Missing) == 0 {
		return true
	}
	for _, missing := range requestError.Missing {
		for _, path := range paths {
			if matches(missing, path) {
				return true
			}
		}
	}
	return false
}

func isWithin(path string, parent string) bool {
	steps, parentSteps := strings.Split(path, "."), strings.Split(parent, ".")
	return len(steps) >= len(parentSteps) &&
		slices.EqualFunc(steps[:len(parentSteps)], parentSteps, func(step, parentStep string) bool {
			return step == parentStep || step == "*" || parentStep == "*"
		})
}

// FieldPaths 返回 parent 下各字段的路径
func FieldPaths(parent string, fields ...string) []string {
	paths := make([]string, len(fields))
	for index, field := range fields {
		paths[index] = parent + "." + field
	}
	return paths
}

// newRequestError 把 response 中出错的位置置为 null 并返回对应的错误
func newRequestError(response Response, retries int) *RequestError {
	requestError := &RequestError{
		Operation: operationName(response),
		Message:   describeErrors(response.Errors, retries),
	}
	missing := make([]string, 0, len(response.Errors))
	for _, responseError := range response.Errors {
		path := nullifyPath(response.Data, responseError.Path)
		if len(path) == 0 {
			return requestError
		}
		missing = append(missing, formatPath(path))
	}
	requestError.Missing = missing
	return requestError
}

func describeErrors(responseErrors []ResponseError, retries int) string {
	const maxListed = 3
	listed := make([]string, 0, maxListed)
	for _, responseError := range responseErrors[:min(len(responseErrors), maxListed)] {
		item := responseError.Message
		if len(responseError.Path) > 0 {
			item += fmt.Sprintf(" (%s)", formatPath(responseError.Path))
		}
		listed = append(listed, item)
	}
	description := strings.Join(listed, "; ")
	if len(responseErrors) > 1 {
		description = i18n.T("gql.errors_with_total", "errors", description, "total", len(responseErrors))
	}
	if retries > 0 {
		description = i18n.T("gql.errors_with_retries", "errors", description, "retries", retries)
	}
	return description
}

func formatPath(path []any) string {
	steps := make([]string, len(path))
	for index, step := range path {
		steps[index] = fmt.Sprint(step)
	}
	return strings.Join(steps, ".")
}

// nullifyPath 把 path 处置为 null，返回数据中实际为 null 的位置，找不到时返回空
// 必填字段出错时 GraphQL 会改为让上级为 null，这时返回的是上级的位置
func nullifyPath(data any, path []any) []any {
	current := data
	for depth, step := range path {
		isLast := depth == len(path)-1
		switch node := current.(type) {
		case nil:
			return path[:depth]
		case map[string]any:
			key, ok := step.(string)
			if !ok {
				return nil
			}
			if isLast {
				node[key] = nil
			}
			if current, ok = node[key]; !ok {
				return nil
			}
		case []any:
			index, ok := step.(float64)
			if !ok || index < 0 || index >= float64(len(node)) {
				return nil
			}
			if isLast {
				node[int(index)] = nil
			}
			current = node[int(index)]
		default:
			return nil
		}
	}
	return path
}
