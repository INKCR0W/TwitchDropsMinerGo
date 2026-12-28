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
			return 0, fmt.Errorf("重新打开日志文件失败: %w", err)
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
			_, warningErr = fmt.Fprintf(os.Stderr, "警告: 轮转日志文件失败，已重新打开，继续写入当前文件: %v\n", err)
			if warningErr != nil {
				warningErr = errors.Join(err, fmt.Errorf("输出日志轮转警告失败: %w", warningErr))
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
		reopenErr = fmt.Errorf("重新打开日志文件失败: %w", reopenErr)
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
		return fmt.Errorf("检查日志文件失败: %w", err)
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
		return fmt.Errorf("轮转日志文件失败: %w", err)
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
			return fmt.Errorf("轮转日志备份 %q 到 %q 失败: %w", src, dst, err)
		}
	}
	return nil
}

func pruneBackups(path string, maxBackups int) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("枚举日志备份失败: %w", err)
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
		return false, fmt.Errorf("检查日志备份 %q 失败: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("日志备份 %q 不是普通文件", path)
	}
	return true, nil
}

func removeBackup(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除日志备份 %q 失败: %w", path, err)
	}
	return nil
}
