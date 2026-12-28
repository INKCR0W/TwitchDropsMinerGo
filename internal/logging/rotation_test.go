package logging

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRotateBackupsKeepsBackupsWhenActiveRenameFails(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "miner.log")
	backups := map[string]string{".1": "one", ".2": "two", ".3": "three"}
	writeLogFiles(t, path, backups)
	// 活动文件不存在，改名必然失败
	for range 2 {
		err := rotateBackups(path, 3)
		var linkErr *os.LinkError
		if !errors.As(err, &linkErr) || linkErr.Op != "rename" || linkErr.Old != path || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("应保留活动文件的 rename 错误: %v", err)
		}
		assertLogFiles(t, path, backups)
	}
}

func TestRotationKeepsNewestBackupsInOrder(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "miner.log")
	rf := openRotatingFile(t, path, 6, 3)
	writeLogRecord(t, rf, "oversized")
	assertLogFiles(t, path, map[string]string{"": "oversized"})
	for i := range 9 {
		writeLogRecord(t, rf, fmt.Sprintf("r%02d", i))
	}
	assertLogFiles(t, path, map[string]string{"": "r08", ".1": "r06r07", ".2": "r04r05", ".3": "r02r03"})
}

func TestRotationRestoresInterruptedRotation(t *testing.T) {
	for name, backups := range map[string]map[string]string{
		"active renamed":  {".0": "pending", ".1": "one", ".2": "two", ".3": "three"},
		"oldest removed":  {".0": "pending", ".1": "one", ".2": "two"},
		"partly shifted":  {".0": "pending", ".1": "one", ".3": "two"},
		"only .0 pending": {".0": "pending", ".2": "one", ".3": "two"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "miner.log")
			writeLogFiles(t, path, backups)
			writeLogFiles(t, path, map[string]string{"": "current"})
			openRotatingFile(t, path, int64(len("current")), 3)
			assertLogFiles(t, path, map[string]string{"": "", ".1": "current", ".2": "pending", ".3": "one"})
		})
	}
}

func TestRotateBackupsStopsAtNonRegularBackup(t *testing.T) {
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
			if err == nil || !strings.Contains(err.Error(), strconv.Quote(blockedBackup)) {
				t.Errorf("错误应指明不是普通文件的备份: %v", err)
			}
			contents[path+".0"] = contents[path]
			delete(contents, path)
			for name, want := range contents {
				got, err := os.ReadFile(name)
				if err != nil || string(got) != want {
					t.Errorf("失败后文件应保持完好 %s: got=%q want=%q err=%v", name, got, want, err)
				}
			}
		})
	}
}

func TestRotationFailurePausesRetries(t *testing.T) {
	stderr := captureStderr(t)
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "miner.log")
		blocker := path + ".1"
		if err := os.Mkdir(blocker, 0o700); err != nil {
			t.Fatal(err)
		}
		rf := openRotatingFile(t, path, 3, 3)
		for _, record := range []string{"r00", "r01", "r02", "r03"} {
			writeLogRecord(t, rf, record)
		}
		time.Sleep(rotationRetryInterval - time.Nanosecond)
		writeLogRecord(t, rf, "r04")
		assertWarningCount(t, stderr, 1)

		time.Sleep(time.Nanosecond)
		writeLogRecord(t, rf, "r05")
		assertWarningCount(t, stderr, 2)

		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		writeLogRecord(t, rf, "r06")
		assertLogFiles(t, path, map[string]string{".0": "r00", "": "r01r02r03r04r05r06"})

		time.Sleep(rotationRetryInterval)
		writeLogRecord(t, rf, "r07")
		assertLogFiles(t, path, map[string]string{"": "r07", ".1": "r01r02r03r04r05r06", ".2": "r00"})
		assertWarningCount(t, stderr, 2)
	})
}

func TestRotationFailureKeepsCountingActualSize(t *testing.T) {
	stderr := captureStderr(t)
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "miner.log")
		writeLogFiles(t, path, map[string]string{".0": "pending"})
		if err := os.Mkdir(path+".1", 0o700); err != nil {
			t.Fatal(err)
		}
		rf := openRotatingFile(t, path, 6, 3)
		for _, record := range []string{"r00", "r01", "r02"} {
			writeLogRecord(t, rf, record)
		}
		assertWarningCount(t, stderr, 1)

		time.Sleep(rotationRetryInterval)
		writeLogRecord(t, rf, "r03")
		assertWarningCount(t, stderr, 2)
	})
}

func openRotatingFile(t *testing.T, path string, maxSize int64, maxBackups int) *rotatingFile {
	t.Helper()
	rf, err := newRotatingFile(path, maxSize, maxBackups)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rf.Close(); err != nil {
			t.Error(err)
		}
	})
	return rf
}

func writeLogRecord(t *testing.T, rf *rotatingFile, record string) {
	t.Helper()
	if n, err := rf.Write([]byte(record)); n != len(record) || err != nil {
		t.Fatalf("写入 %q 失败: n=%d err=%v", record, n, err)
	}
}

func writeLogFiles(t *testing.T, path string, contents map[string]string) {
	t.Helper()
	for suffix, content := range contents {
		if err := os.WriteFile(path+suffix, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// assertLogFiles 要求日志目录里恰好只有 want 列出的文件，键为日志路径后缀
func assertLogFiles(t *testing.T, path string, want map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string, len(entries))
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(filepath.Dir(path), entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		got[strings.TrimPrefix(entry.Name(), filepath.Base(path))] = string(content)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("日志文件不匹配:\n got=%v\nwant=%v", got, want)
	}
}

func captureStderr(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = file
	t.Cleanup(func() {
		os.Stderr = original
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	return path
}

func assertWarningCount(t *testing.T, stderr string, want int) {
	t.Helper()
	output, err := os.ReadFile(stderr)
	if err != nil {
		t.Fatal(err)
	}
	if got := bytes.Count(output, []byte("警告: 轮转日志文件失败")); got != want {
		t.Fatalf("轮转警告次数: got=%d want=%d\n%s", got, want, output)
	}
}
