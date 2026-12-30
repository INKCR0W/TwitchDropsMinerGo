package storage

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"twitchdropsminergo/internal/i18n"
)

var ErrCorrupt = i18n.Error("storage.file_corrupt")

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

// LoadJSONFile 读取程序自有文件，把内容叠加到默认值的独立 JSON 快照，失败时用新快照尝试 .bak
// defaults 必须支持 JSON 往返，快照遵循其 JSON 编解码语义
func LoadJSONFile[T any](path string, defaults T) (T, error) {
	value, err := snapshotDefaults(defaults)
	if err != nil {
		return value, err
	}

	data, sourcePath, err := readPrimaryOrBackup(path, os.ReadFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return value, nil
		}

		var zero T
		return zero, i18n.Error("storage.read_failed", "error", err)
	}

	if err := json.Unmarshal(data, &value); err != nil {
		parseErr := i18n.Error("storage.parse_failed", "path", strconv.Quote(sourcePath), "error", err)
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
			return zero, errors.Join(parseErr, i18n.Error("storage.read_backup_failed", "error", backupErr))
		}
		value, backupErr = snapshotDefaults(defaults)
		if backupErr != nil {
			return value, backupErr
		}
		if backupErr := json.Unmarshal(backupData, &value); backupErr != nil {
			return zero, errors.Join(ErrCorrupt, parseErr, i18n.Error("storage.parse_failed", "path", strconv.Quote(backupPath), "error", backupErr))
		}
		return value, nil
	}

	return value, nil
}

func snapshotDefaults[T any](defaults T) (T, error) {
	var value, zero T
	data, err := json.Marshal(defaults)
	if err != nil {
		return zero, i18n.Error("storage.encode_defaults_failed", "error", err)
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return zero, i18n.Error("storage.decode_defaults_failed", "error", err)
	}
	return value, nil
}

func MarshalJSONFile(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, i18n.Error("storage.encode_failed", "error", err)
	}
	return append(data, '\n'), nil
}

// SaveJSONFile 保存程序自有文件，替换期间用 .bak 保留旧内容
// 返回错误表示新 JSON 没有生效；替换主文件之后的清理备份、同步目录失败只记录警告
func SaveJSONFile(path string, value any) error {
	return saveJSONFile(path, value, replaceWithBackup, syncDir)
}

func saveJSONFile(path string, value any, replace func(tempPath, path string) error, syncDirectory func(string) error) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return i18n.Error("storage.create_directory_failed", "error", err)
	}

	data, err := MarshalJSONFile(value)
	if err != nil {
		return err
	}

	tempFile, err := os.CreateTemp(directory, filepath.Base(path)+".*.tmp")
	if err != nil {
		return i18n.Error("storage.create_temp_failed", "error", err)
	}

	tempPath := tempFile.Name()
	defer func() {
		_ = os.Remove(tempPath)
	}()

	if _, err := tempFile.Write(data); err != nil {
		_ = tempFile.Close()
		return i18n.Error("storage.write_temp_failed", "error", err)
	}

	if err := tempFile.Sync(); err != nil {
		_ = tempFile.Close()
		return i18n.Error("storage.sync_temp_failed", "error", err)
	}

	if err := tempFile.Close(); err != nil {
		return i18n.Error("storage.close_temp_failed", "error", err)
	}

	if err := replace(tempPath, path); err != nil {
		return err
	}

	if err := syncDirectory(directory); err != nil {
		slog.Warn("storage.sync_directory_failed", "path", path, "directory", directory, "error", err)
	}

	return nil
}

func replaceWithBackup(tempPath, path string) error {
	backupPath := backupPathFor(path)
	if err := rotateToBackup(path, backupPath); err != nil {
		return err
	}

	if err := replaceFromTemp(tempPath, path, backupPath); err != nil {
		return err
	}

	// 主文件完好时不会读取备份，没清掉的由下次保存删除
	if err := os.Remove(backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("storage.cleanup_backup_failed", "path", backupPath, "error", err)
	}
	return nil
}

func replaceDirectly(tempPath, path string) error {
	if err := os.Rename(tempPath, path); err != nil {
		return i18n.Error("storage.replace_failed", "error", err)
	}
	return nil
}

func replaceFromTemp(tempPath, path, backupPath string) error {
	if replaceErr := replaceDirectly(tempPath, path); replaceErr != nil {
		if restoreErr := restoreFromBackup(path, backupPath); restoreErr != nil {
			return errors.Join(replaceErr, i18n.Error("storage.restore_backup_failed", "error", restoreErr))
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
		return i18n.Error("storage.check_existing_failed", "error", err)
	}

	if err := os.Remove(backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return i18n.Error("storage.remove_old_backup_failed", "error", err)
	}

	if err := os.Rename(path, backupPath); err != nil {
		return i18n.Error("storage.create_backup_failed", "error", err)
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
		return i18n.Error("storage.remove_restore_target_failed", "error", err)
	}
	return os.Rename(backupPath, path)
}

func backupPathFor(path string) string {
	return path + ".bak"
}
