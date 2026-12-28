package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"unicode/utf8"
)

// LoadUserFile 读取用户手写的文件，把内容叠加到默认值的独立 JSON 快照，文件不存在时返回默认值
// 只认 path 本身：同名 .bak 属于用户，解析失败时直接返回带行列的错误
func LoadUserFile[T any](path string, defaults T) (T, error) {
	var zero T
	value, err := snapshotDefaults(defaults)
	if err != nil {
		return zero, err
	}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return value, nil
	}
	if err != nil {
		return zero, fmt.Errorf("读取 JSON 文件失败: %w", err)
	}

	if err := json.Unmarshal(data, &value); err != nil {
		return zero, fmt.Errorf("解析 JSON 文件 %q 失败: %w", path, locateJSONError(data, err))
	}
	return value, nil
}

// SaveUserFile 直接替换用户手写的文件，不创建也不改动同名 .bak；失败时原文件保持不变
func SaveUserFile(path string, value any) error {
	return saveJSONFile(path, value, replaceDirectly, syncDir)
}

func locateJSONError(data []byte, err error) error {
	var offset int64
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntaxErr):
		offset = syntaxErr.Offset
	case errors.As(err, &typeErr):
		offset = typeErr.Offset
	default:
		return err
	}

	// 去掉末尾空白，使内容提前结束的错误指向最后一处内容而不是空行
	read := bytes.TrimRight(data[:offset], " \t\r\n")
	line := bytes.Count(read, []byte("\n")) + 1
	column := max(1, utf8.RuneCount(read[bytes.LastIndexByte(read, '\n')+1:]))
	return fmt.Errorf("第 %d 行第 %d 列: %w", line, column, err)
}
