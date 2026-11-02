//go:build linux || darwin

package storage

import (
	"os"
	"syscall"
)

func syncDirectoryFile(dir *os.File) error {
	// Darwin 的 os.File.Sync 使用 F_FULLFSYNC，不适用于目录
	if err := syscall.Fsync(int(dir.Fd())); err != nil {
		return &os.PathError{Op: "fsync", Path: dir.Name(), Err: err}
	}
	return nil
}
