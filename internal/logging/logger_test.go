package logging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"twitchdropsminergo/internal/config"
)

func TestNewCreatesLogFileWithPrivatePermissions(t *testing.T) {
	t.Parallel()

	logFile := filepath.Join(t.TempDir(), "logs", "miner-server.log")
	logger, closeFn, err := New(config.LoggingSettings{
		Level:       "info",
		Format:      "text",
		FileEnabled: true,
	}, logFile)
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	logger.Info("hello")
	if err := closeFn(); err != nil {
		t.Fatalf("close 返回错误: %v", err)
	}

	got, err := privateFilePermissionForTest(logFile)
	if err != nil {
		t.Fatalf("读取日志文件权限失败: %v", err)
	}
	if got != 0o600 {
		t.Fatalf("日志文件权限不匹配: got=%#o want=0600", got)
	}
}

func TestNewRotatesOversizedLogFile(t *testing.T) {
	t.Parallel()

	logFile := filepath.Join(t.TempDir(), "logs", "miner-server.log")
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(logFile, []byte("0123456789"), 0o600); err != nil {
		t.Fatalf("写入旧日志失败: %v", err)
	}

	logger, closeFn, err := New(config.LoggingSettings{
		Level:        "info",
		Format:       "text",
		FileEnabled:  true,
		MaxSizeBytes: 5,
		MaxBackups:   2,
	}, logFile)
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	logger.LogAttrs(context.Background(), slog.LevelInfo, "new")
	if err := closeFn(); err != nil {
		t.Fatalf("close 返回错误: %v", err)
	}

	if _, err := os.Stat(logFile + ".1"); err != nil {
		t.Fatalf("应生成 .1 备份: %v", err)
	}
}

func TestNewRotatesDuringRun(t *testing.T) {
	t.Parallel()

	logFile := filepath.Join(t.TempDir(), "logs", "miner-server.log")
	const maxSize = int64(256)

	logger, closeFn, err := New(config.LoggingSettings{
		Level:        "info",
		Format:       "text",
		FileEnabled:  true,
		MaxSizeBytes: maxSize,
		MaxBackups:   3,
	}, logFile)
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}

	// 运行期持续写入，远超 MaxSizeBytes；活动日志文件必须保持有界，而不是无限增长
	for i := 0; i < 200; i++ {
		logger.LogAttrs(context.Background(), slog.LevelInfo, "运行期日志行", slog.Int("i", i))
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close 返回错误: %v", err)
	}

	info, err := os.Stat(logFile)
	if err != nil {
		t.Fatalf("读取活动日志文件失败: %v", err)
	}
	// 活动文件大小应受 MaxSizeBytes 约束（允许一行的溢出：轮转在写入前检查）
	if info.Size() > maxSize*2 {
		t.Fatalf("活动日志文件未按大小轮转，size=%d 超过上限约束", info.Size())
	}
	if _, err := os.Stat(logFile + ".1"); err != nil {
		t.Fatalf("运行期应生成轮转备份 .1: %v", err)
	}
}

func TestRotateBackupsStopsWhenBackupRemovalFails(t *testing.T) {
	for _, maxBackups := range []int{1, 2} {
		t.Run(fmt.Sprintf("backups=%d", maxBackups), func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "miner.log")
			blockedBackup := fmt.Sprintf("%s.%d", path, maxBackups)
			if err := os.Mkdir(blockedBackup, 0o700); err != nil {
				t.Fatal(err)
			}
			contents := map[string]string{
				path:                                     "current",
				filepath.Join(blockedBackup, "sentinel"): "keep",
			}
			if maxBackups > 1 {
				contents[path+".1"] = "one"
			}
			for name, content := range contents {
				if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			err := rotateBackups(path, maxBackups)
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) || pathErr.Op != "remove" || pathErr.Path != blockedBackup {
				t.Errorf("应保留备份删除错误: %v", err)
			}
			for name, want := range contents {
				got, err := os.ReadFile(name)
				if err != nil || string(got) != want {
					t.Errorf("失败后文件应保持完好 %s: got=%q want=%q err=%v", name, got, want, err)
				}
			}
		})
	}
}

func TestRotateBackupsAllowsMissingBackups(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "miner.log")
	if err := os.WriteFile(path, []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rotateBackups(path, 3); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{path + ".1": "current", path + ".2": "one"} {
		got, err := os.ReadFile(name)
		if err != nil || string(got) != want {
			t.Errorf("备份内容 %s: got=%q want=%q err=%v", name, got, want, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("活动文件应已移入备份: %v", err)
	}
}

func TestRotateBackupsReturnsMissingSourceRenameError(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "miner.log")
	err := rotateBackups(path, 1)
	var linkErr *os.LinkError
	if !errors.As(err, &linkErr) || linkErr.Op != "rename" || linkErr.Old != path ||
		linkErr.New != path+".1" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("应保留源文件缺失的 rename 错误: %v", err)
	}
}

func TestRotatingFileWriteAfterCloseDoesNotPanic(t *testing.T) {
	t.Parallel()

	logFile := filepath.Join(t.TempDir(), "logs", "miner-server.log")
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}

	rf, err := newRotatingFile(logFile, 0, 0)
	if err != nil {
		t.Fatalf("newRotatingFile 返回错误: %v", err)
	}
	if err := rf.Close(); err != nil {
		t.Fatalf("Close 返回错误: %v", err)
	}

	// 关闭后仍被残留 goroutine 写入时应返回错误，而不是解引用 nil 造成 panic
	if _, err := rf.Write([]byte("late write")); err == nil {
		t.Fatal("关闭后写入应返回错误")
	}
}

func TestRotatingFileRecoversAfterRotationFailure(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "miner.log")
	rf, err := newRotatingFile(path, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rf.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := rf.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	// 非空目录不能被删除或被日志文件替换，让轮转失败但活动文件仍可打开
	if err := os.Mkdir(path+".1", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".1", "blocker"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := rf.Write([]byte("new")); n != 3 || err != nil {
		t.Fatalf("轮转失败后应继续写入: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "oldnew" {
		t.Fatalf("日志内容: got=%q err=%v", got, err)
	}
}

func TestRotatingFileRetriesAfterReopenFailure(t *testing.T) {
	for _, closeBeforeRetry := range []bool{false, true} {
		name := "retry"
		if closeBeforeRetry {
			name = "close"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "miner.log")
			rf, err := newRotatingFile(path, 3, 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := rf.Close(); err != nil {
					t.Error(err)
				}
			})
			if _, err := rf.Write([]byte("old")); err != nil {
				t.Fatal(err)
			}
			blocker := filepath.Join(dir, "blocker")
			if err := os.WriteFile(blocker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			// 保留有效句柄，以无效路径同时触发轮转和重开失败
			rf.path = filepath.Join(blocker, "log")
			n, err := rf.Write([]byte("lost"))
			if n != 0 || err == nil {
				t.Fatalf("双失败应返回零写入和错误: n=%d err=%v", n, err)
			}
			if (!hasFileErrorOperation(err, "rename") && !hasFileErrorOperation(err, "remove")) ||
				!hasFileErrorOperation(err, "open") {
				t.Fatalf("应保留轮转和重开两个错误: %v", err)
			}
			if rf.file != nil {
				t.Fatal("重开失败后不能保留已关闭句柄")
			}
			if n, err := rf.Write([]byte("retry")); n != 0 || err == nil || errors.Is(err, os.ErrClosed) {
				t.Fatalf("路径仍不可用时应返回重开错误: n=%d err=%v", n, err)
			}
			rf.path = path
			if closeBeforeRetry {
				if err := rf.Close(); err != nil {
					t.Fatal(err)
				}
				if err := rf.Close(); err != nil {
					t.Fatalf("重复关闭应成功: %v", err)
				}
				if n, err := rf.Write([]byte("late")); n != 0 || !errors.Is(err, os.ErrClosed) {
					t.Fatalf("显式关闭后禁止重开: n=%d err=%v", n, err)
				}
				return
			}
			if n, err := rf.Write([]byte("resumed")); n != 7 || err != nil {
				t.Fatalf("路径恢复后应重新打开并写入: n=%d err=%v", n, err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != "resumed" {
				t.Fatalf("恢复后的日志内容: got=%q err=%v", got, err)
			}
		})
	}
}

func hasFileErrorOperation(err error, operation string) bool {
	switch fileErr := err.(type) {
	case *os.PathError:
		return fileErr.Op == operation
	case *os.LinkError:
		return fileErr.Op == operation
	case interface{ Unwrap() []error }:
		for _, child := range fileErr.Unwrap() {
			if hasFileErrorOperation(child, operation) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return hasFileErrorOperation(fileErr.Unwrap(), operation)
	}
	return false
}

func TestRotatingFileRecoversAfterCloseFailure(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "miner.log")
	rf, err := newRotatingFile(path, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rf.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := rf.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	// 提前关闭底层句柄，让轮转中的 Close 返回错误
	if err := rf.file.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := rf.Write([]byte("new")); n != 3 || err != nil {
		t.Fatalf("关闭失败后应重新打开并写入: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "oldnew" {
		t.Fatalf("日志内容: got=%q err=%v", got, err)
	}
}

func TestRotatingFileWritesWhenRotationWarningFails(t *testing.T) {
	const childEnv = "LOGGING_TEST_CLOSED_STDERR"
	if os.Getenv(childEnv) != "1" {
		t.Parallel()
		// 只在子进程关闭 stderr，避免影响并行测试和测试框架
		cmd := exec.Command(os.Args[0], "-test.run=^TestRotatingFileWritesWhenRotationWarningFails$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("子进程测试失败: %v\n%s", err, output)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "miner.log")
	rf, err := newRotatingFile(path, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rf.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := rf.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := rf.file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Stderr.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := rf.Write([]byte("new")); n != 3 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("警告输出失败仍应写入并返回错误: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "oldnew" {
		t.Fatalf("日志内容: got=%q err=%v", got, err)
	}
}
