package logging

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"twitchdropsminergo/internal/config"
)

func New(settings config.LoggingSettings, logFile string) (*slog.Logger, func() error, error) {
	level, err := parseLevel(settings.Level)
	if err != nil {
		return nil, nil, err
	}

	writer := io.Writer(os.Stdout)
	closeFn := func() error { return nil }
	if settings.FileEnabled {
		if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
			return nil, nil, fmt.Errorf("创建日志目录失败: %w", err)
		}

		file, err := newRotatingFile(logFile, settings.MaxSizeBytes, settings.MaxBackups)
		if err != nil {
			return nil, nil, fmt.Errorf("打开日志文件失败: %w", err)
		}

		writer = io.MultiWriter(os.Stdout, file)
		closeFn = file.Close
	}

	options := &slog.HandlerOptions{
		AddSource: settings.AddSource,
		Level:     level,
	}

	var handler slog.Handler
	switch settings.Format {
	case "json":
		handler = slog.NewJSONHandler(writer, options)
	default:
		handler = slog.NewTextHandler(writer, options)
	}

	return slog.New(handler), closeFn, nil
}

type rotatingFile struct {
	mu         sync.Mutex
	path       string
	maxSize    int64
	maxBackups int
	file       *os.File
	size       int64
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
	if rf.rotationEnabled() && rf.size > 0 && rf.size+int64(len(p)) > rf.maxSize {
		if err := rf.rotateLocked(); err != nil {
			status := "已重新打开，继续写入当前文件"
			if rf.file == nil {
				status = "重新打开失败，等待下次写入重试"
			}
			_, warningErr = fmt.Fprintf(os.Stderr, "警告: 轮转日志文件失败，%s: %v\n", status, err)
			if warningErr != nil {
				warningErr = errors.Join(err, fmt.Errorf("输出日志轮转警告失败: %w", warningErr))
			}
			if rf.file == nil {
				return 0, errors.Join(err, warningErr)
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

	backups, err := listBackups(path)
	if err != nil {
		return err
	}
	if err := pruneBackups(path, backups, maxBackups); err != nil {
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

	return rotateExistingBackups(path, backups, maxBackups)
}

func rotateBackups(path string, maxBackups int) error {
	if maxBackups <= 0 {
		return nil
	}

	backups, err := listBackups(path)
	if err != nil {
		return err
	}
	if err := pruneBackups(path, backups, maxBackups); err != nil {
		return err
	}
	return rotateExistingBackups(path, backups, maxBackups)
}

type logBackup struct {
	index     int
	isRegular bool
}

func listBackups(path string) ([]logBackup, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("枚举日志备份失败: %w", err)
	}
	prefix := filepath.Base(path) + "."
	var backups []logBackup
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		index, err := strconv.Atoi(suffix)
		if err != nil || index <= 0 || strconv.Itoa(index) != suffix {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, fmt.Errorf("检查日志备份 %q 失败: %w", entry.Name(), err)
		}
		backups = append(backups, logBackup{index: index, isRegular: info.Mode().IsRegular()})
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].index > backups[j].index })
	return backups, nil
}

func pruneBackups(path string, backups []logBackup, maxBackups int) error {
	for _, backup := range backups {
		if backup.index > maxBackups && backup.isRegular {
			if err := removeBackup(fmt.Sprintf("%s.%d", path, backup.index)); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeBackup(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("检查日志备份 %q 失败: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("删除日志备份 %q 失败: %w", path,
			&os.PathError{Op: "remove", Path: path, Err: errors.New("日志备份不是普通文件")})
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("删除日志备份 %q 失败: %w", path, err)
	}
	return nil
}

func rotateExistingBackups(path string, backups []logBackup, maxBackups int) error {
	for _, backup := range backups {
		if backup.index >= maxBackups {
			continue
		}
		src := fmt.Sprintf("%s.%d", path, backup.index)
		info, err := os.Lstat(src)
		if err != nil {
			return fmt.Errorf("检查日志备份 %q 失败: %w", src, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("轮转日志备份 %q 失败: %w", src,
				&os.PathError{Op: "rename", Path: src, Err: errors.New("日志备份不是普通文件")})
		}
		dst := fmt.Sprintf("%s.%d", path, backup.index+1)
		if err := removeBackup(dst); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			return fmt.Errorf("轮转日志备份 %q 到 %q 失败: %w", src, dst, err)
		}
	}

	backupPath := path + ".1"
	if err := removeBackup(backupPath); err != nil {
		return err
	}
	if err := os.Rename(path, backupPath); err != nil {
		return fmt.Errorf("轮转日志文件失败: %w", err)
	}
	return nil
}

func parseLevel(level string) (slog.Level, error) {
	switch level {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("日志级别 %q 不受支持", level)
	}
}
