package storage

import (
	"errors"
	"fmt"
	"os"

	"twitchdropsminergo/internal/i18n"
)

// Quarantine 描述一次损坏文件隔离，Moved 是文件移走后的路径
type Quarantine struct {
	Path  string
	Moved []string
	Cause error
}

// LoadOrQuarantine 在文件损坏且没有可用备份时隔离它们并返回传入的 defaults，只用于程序自有文件
// Quarantine 非 nil 表示原有数据没有加载，由调用方告知用户
func LoadOrQuarantine[T any](path string, defaults T) (T, *Quarantine, error) {
	value, err := LoadJSONFile(path, defaults)
	if !errors.Is(err, ErrCorrupt) {
		return value, nil, err
	}

	moved, quarantineErr := QuarantineCorrupt(path)
	if quarantineErr != nil {
		return value, nil, i18n.Error("storage.quarantine_failed", "moved", fmt.Sprintf("%q", moved), "error", errors.Join(quarantineErr, err))
	}
	return defaults, &Quarantine{Path: path, Moved: moved, Cause: err}, nil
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
