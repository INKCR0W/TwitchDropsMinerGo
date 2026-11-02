package logging

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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

		if err := rotateIfNeeded(logFile, settings.MaxSizeBytes, settings.MaxBackups); err != nil {
			return nil, nil, err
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

func rotateBackups(path string, maxBackups int) error {
	if maxBackups <= 0 {
		return nil
	}

	for i := maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", path, i)
		dst := fmt.Sprintf("%s.%d", path, i+1)
		if _, err := os.Stat(src); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("检查日志备份 %q 失败: %w", src, err)
		}
		if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("删除日志备份 %q 失败: %w", dst, err)
		}
		if err := os.Rename(src, dst); err != nil {
			return fmt.Errorf("轮转日志备份 %q 到 %q 失败: %w", src, dst, err)
		}
	}

	backupPath := path + ".1"
	if err := os.Remove(backupPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除日志备份 %q 失败: %w", backupPath, err)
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
