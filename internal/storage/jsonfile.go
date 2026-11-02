package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

var ErrCorrupt = errors.New("JSON 文件已损坏或无法解析")

type JSONFile[T any] struct {
	path     string
	defaults T
}

func NewJSONFile[T any](path string, defaults T) *JSONFile[T] {
	return &JSONFile[T]{
		path:     path,
		defaults: defaults,
	}
}

func (f *JSONFile[T]) Load() (T, error) {
	return LoadJSONFile(f.path, f.defaults)
}

func (f *JSONFile[T]) Save(value T) error {
	return SaveJSONFile(f.path, value)
}

// LoadJSONFile 把文件内容叠加到默认值的独立 JSON 快照,失败时用新快照尝试备份
// defaults 必须支持 JSON 往返,快照遵循其 JSON 编解码语义
func LoadJSONFile[T any](path string, defaults T) (T, error) {
	defaultData, err := json.Marshal(defaults)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("序列化 JSON 默认值失败: %w", err)
	}
	value, err := decodeJSONDefaults[T](defaultData)
	if err != nil {
		return value, err
	}

	data, sourcePath, err := readPrimaryOrBackup(path, os.ReadFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return value, nil
		}

		var zero T
		return zero, fmt.Errorf("读取 JSON 文件失败: %w", err)
	}

	if err := json.Unmarshal(data, &value); err != nil {
		parseErr := fmt.Errorf("解析 JSON 文件 %q 失败: %w", sourcePath, err)
		var zero T
		backupPath := backupPathFor(path)
		if sourcePath == backupPath {
			return zero, errors.Join(ErrCorrupt, parseErr)
		}

		backupData, backupErr := os.ReadFile(backupPath)
		if errors.Is(backupErr, os.ErrNotExist) {
			return zero, errors.Join(ErrCorrupt, parseErr)
		}
		if backupErr != nil {
			return zero, errors.Join(parseErr, fmt.Errorf("读取 JSON 备份失败: %w", backupErr))
		}
		value, backupErr = decodeJSONDefaults[T](defaultData)
		if backupErr != nil {
			return value, backupErr
		}
		if backupErr := json.Unmarshal(backupData, &value); backupErr != nil {
			return zero, errors.Join(ErrCorrupt, parseErr, fmt.Errorf("解析 JSON 文件 %q 失败: %w", backupPath, backupErr))
		}
		return value, nil
	}

	return value, nil
}

func decodeJSONDefaults[T any](data []byte) (T, error) {
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		var zero T
		return zero, fmt.Errorf("解析 JSON 默认值失败: %w", err)
	}
	return value, nil
}

func MarshalJSONFile(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("序列化 JSON 失败: %w", err)
	}
	return append(data, '\n'), nil
}

// SaveJSONFile 成功表示新 JSON 已替换主文件；目录同步失败会记录警告，断电持久性仍未确认
func SaveJSONFile(path string, value any) error {
	return saveJSONFile(path, value, syncDir)
}

func saveJSONFile(path string, value any, syncDirectory func(string) error) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}

	data, err := MarshalJSONFile(value)
	if err != nil {
		return err
	}

	tempFile, err := os.CreateTemp(directory, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}

	tempPath := tempFile.Name()
	defer func() {
		_ = os.Remove(tempPath)
	}()

	if _, err := tempFile.Write(data); err != nil {
		_ = tempFile.Close()
		return fmt.Errorf("写入临时文件失败: %w", err)
	}

	if err := tempFile.Sync(); err != nil {
		_ = tempFile.Close()
		return fmt.Errorf("同步临时文件失败: %w", err)
	}

	if err := tempFile.Close(); err != nil {
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}

	backupPath := backupPathFor(path)
	if err := rotateToBackup(path, backupPath); err != nil {
		return err
	}

	if err := replaceFromTemp(tempPath, path, backupPath); err != nil {
		return err
	}

	if err := os.Remove(backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清理备份文件失败: %w", err)
	}

	// 文件已发布，返回保存失败会使调用方回滚内存并与磁盘内容不一致
	if err := syncDirectory(directory); err != nil {
		slog.Warn("JSON 文件已替换，目录同步失败，断电持久性未确认", "path", path, "directory", directory, "error", err)
	}

	return nil
}

func replaceFromTemp(tempPath, path, backupPath string) error {
	if err := os.Rename(tempPath, path); err != nil {
		replaceErr := fmt.Errorf("替换 JSON 文件失败: %w", err)
		if restoreErr := restoreFromBackup(path, backupPath); restoreErr != nil {
			return errors.Join(replaceErr, fmt.Errorf("恢复 JSON 备份失败: %w", restoreErr))
		}
		return replaceErr
	}
	return nil
}

func readPrimaryOrBackup(path string, readFile func(string) ([]byte, error)) ([]byte, string, error) {
	data, err := readFile(path)
	if err == nil {
		return data, path, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}

	backupPath := backupPathFor(path)
	backupData, backupErr := readFile(backupPath)
	if backupErr == nil {
		return backupData, backupPath, nil
	}
	if !errors.Is(backupErr, os.ErrNotExist) {
		return nil, "", backupErr
	}

	// 保存可能已发布新主文件并清理备份，再读一次以跨过这次轮转窗口
	data, err = readFile(path)
	if err != nil {
		return nil, "", err
	}
	return data, path, nil
}

func rotateToBackup(path string, backupPath string) error {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("检查现有文件失败: %w", err)
	}

	if err := os.Remove(backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("删除旧备份失败: %w", err)
	}

	if err := os.Rename(path, backupPath); err != nil {
		return fmt.Errorf("创建备份文件失败: %w", err)
	}

	return nil
}

func restoreFromBackup(path string, backupPath string) error {
	if _, err := os.Stat(backupPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("删除恢复目标失败: %w", err)
	}
	return os.Rename(backupPath, path)
}

func backupPathFor(path string) string {
	return path + ".bak"
}

// QuarantineCorrupt 把 path 及其备份改名为 .corrupt 后缀,返回实际移走的路径
func QuarantineCorrupt(path string) ([]string, error) {
	moved := make([]string, 0, 2)
	for _, source := range []string{path, backupPathFor(path)} {
		if _, err := os.Stat(source); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return moved, err
		}

		target := source + ".corrupt"
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return moved, err
		}
		if err := os.Rename(source, target); err != nil {
			return moved, err
		}
		moved = append(moved, target)
	}

	return moved, nil
}
