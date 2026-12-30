package logging

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"twitchdropsminergo/internal/i18n"
)

const rotationRetryInterval = time.Minute

type rotatingFile struct {
	mu         sync.Mutex
	path       string
	maxSize    int64
	maxBackups int
	file       *os.File
	size       int64
	retryAt    time.Time
	isClosed   bool
}

func newRotatingFile(path string, maxSize int64, maxBackups int) (*rotatingFile, error) {
	if err := rotateIfNeeded(path, maxSize, maxBackups); err != nil {
		return nil, err
	}
	rf := &rotatingFile{path: path, maxSize: maxSize, maxBackups: maxBackups}
	if err := rf.open(); err != nil {
		return nil, err
	}
	return rf, nil
}

func (rf *rotatingFile) open() error {
	file, err := openPrivateAppendFile(rf.path)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	rf.file = file
	rf.size = info.Size()
	return nil
}

func (rf *rotatingFile) rotationEnabled() bool {
	return rf.maxSize > 0 && rf.maxBackups > 0
}

func (rf *rotatingFile) Write(p []byte) (int, error) {
	rf.mu.Lock()
	defer rf.mu.Unlock()

	if rf.isClosed {
		return 0, os.ErrClosed
	}
	if rf.file == nil {
		if err := rf.open(); err != nil {
			return 0, i18n.Error("logging.reopen_failed", "error", err)
		}
	}

	var warningErr error
	isFull := rf.size > 0 && rf.size+int64(len(p)) > rf.maxSize
	if rf.rotationEnabled() && isFull && !time.Now().Before(rf.retryAt) {
		if err := rf.rotateLocked(); err != nil {
			if rf.file == nil {
				return 0, err
			}
			rf.retryAt = time.Now().Add(rotationRetryInterval)
			_, warningErr = fmt.Fprintln(os.Stderr, i18n.T("logging.rotate_failed_continuing", "error", err))
			if warningErr != nil {
				warningErr = errors.Join(err, i18n.Error("logging.print_rotate_warning_failed", "error", warningErr))
			}
		}
	}

	n, err := rf.file.Write(p)
	rf.size += int64(n)
	return n, errors.Join(warningErr, err)
}

func (rf *rotatingFile) rotateLocked() error {
	err := rf.file.Close()
	// Close 即使返回错误也会使句柄失效，重开失败时保留 nil 供下次写入重试
	rf.file = nil
	if err == nil {
		err = rotateBackups(rf.path, rf.maxBackups)
	}
	reopenErr := rf.open()
	if reopenErr != nil {
		reopenErr = i18n.Error("logging.reopen_failed", "error", reopenErr)
	}
	return errors.Join(err, reopenErr)
}

func (rf *rotatingFile) Close() error {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	rf.isClosed = true
	if rf.file == nil {
		return nil
	}
	err := rf.file.Close()
	rf.file = nil
	return err
}

func rotateIfNeeded(path string, maxSize int64, maxBackups int) error {
	if maxSize <= 0 || maxBackups <= 0 {
		return nil
	}

	if err := pruneBackups(path, maxBackups); err != nil {
		return err
	}

	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return i18n.Error("logging.stat_failed", "error", err)
	}
	if info.Size() < maxSize {
		return nil
	}

	return rotateBackups(path, maxBackups)
}

// rotateBackups 先把活动文件改名为 .0 再归位，活动文件被占用时不会反复挤掉旧备份
func rotateBackups(path string, maxBackups int) error {
	if err := pruneBackups(path, maxBackups); err != nil {
		return err
	}
	// 上次轮转中断留下的 .0 必须先归位，否则会被活动文件覆盖
	if err := settlePending(path, maxBackups); err != nil {
		return err
	}
	if err := os.Rename(path, backupPath(path, 0)); err != nil {
		return i18n.Error("logging.rotate_failed", "error", err)
	}
	return settlePending(path, maxBackups)
}

// settlePending 把 .0 移入 .1，已有备份依次后移到第一个空位，没有空位时删除最旧的一份，没有 .0 时不做任何事
func settlePending(path string, maxBackups int) error {
	free := 0
	for ; free <= maxBackups; free++ {
		exists, err := hasBackup(backupPath(path, free))
		if err != nil {
			return err
		}
		if !exists {
			break
		}
	}
	if free > maxBackups {
		free = maxBackups
		// Windows 上以共享删除方式打开的文件可以删除，但不能被改名覆盖
		if err := removeBackup(backupPath(path, free)); err != nil {
			return err
		}
	}

	for ; free > 0; free-- {
		src, dst := backupPath(path, free-1), backupPath(path, free)
		if err := os.Rename(src, dst); err != nil {
			return i18n.Error("logging.shift_backup_failed", "source", strconv.Quote(src), "target", strconv.Quote(dst), "error", err)
		}
	}
	return nil
}

func pruneBackups(path string, maxBackups int) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return i18n.Error("logging.list_backups_failed", "error", err)
	}
	prefix := filepath.Base(path) + "."
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		index, err := strconv.Atoi(suffix)
		if err != nil || index <= maxBackups || strconv.Itoa(index) != suffix {
			continue
		}
		if err := removeBackup(backupPath(path, index)); err != nil {
			return err
		}
	}
	return nil
}

func backupPath(path string, index int) string {
	return fmt.Sprintf("%s.%d", path, index)
}

func hasBackup(path string) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, i18n.Error("logging.check_backup_failed", "path", strconv.Quote(path), "error", err)
	}
	if !info.Mode().IsRegular() {
		return false, i18n.Error("logging.backup_not_regular", "path", strconv.Quote(path))
	}
	return true, nil
}

func removeBackup(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return i18n.Error("logging.delete_backup_failed", "path", strconv.Quote(path), "error", err)
	}
	return nil
}
