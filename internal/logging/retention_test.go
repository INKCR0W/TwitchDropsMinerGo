package logging

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"

	"os"
	"path/filepath"
	"testing"
	"twitchdropsminergo/internal/config"
)

func TestRotatingFilePrunesAfterBackupLimitReduction(t *testing.T) {
	for _, currentExists := range []bool{false, true} {
		t.Run(fmt.Sprintf("current=%t", currentExists), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "miner.log")
			for i := 1; i <= 5; i++ {
				if err := os.WriteFile(fmt.Sprintf("%s.%d", path, i), []byte(fmt.Sprint(i)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if currentExists {
				if err := os.WriteFile(path, []byte("small"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rf, err := newRotatingFile(path, 100, 2)
			if err != nil {
				t.Fatal(err)
			}
			if err := rf.Close(); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 5; i++ {
				name := fmt.Sprintf("%s.%d", path, i)
				got, err := os.ReadFile(name)
				if i > 2 {
					if !os.IsNotExist(err) {
						t.Errorf("backup above reduced limit remains: %s: %v", name, err)
					}
				} else if err != nil || string(got) != fmt.Sprint(i) {
					t.Errorf("retained backup changed: %s: %q, %v", name, got, err)
				}
			}
		})
	}
}

func TestBackupRetentionPreservesOtherEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "miner.log")
	names := []string{".0", ".01", ".03", ".+1", ".-1", ".3.extra", ".999999999999999999999999999999999999", "-other.3"}
	for _, suffix := range names {
		if err := os.WriteFile(path+suffix, []byte(suffix), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(path+".3", 0o700); err != nil {
		t.Fatal(err)
	}
	rf, err := newRotatingFile(path, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range names {
		got, err := os.ReadFile(path + suffix)
		if err != nil || string(got) != suffix {
			t.Errorf("unrelated entry changed: %s: %q %v", suffix, got, err)
		}
	}
	info, err := os.Lstat(path + ".3")
	if err != nil || !info.IsDir() {
		t.Fatalf("directory changed: %v", err)
	}
}

func TestBackupRetentionAndRotationPreserveSymlinks(t *testing.T) {
	for _, index := range []int{1, 2, 3} {
		t.Run(strconv.Itoa(index), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "miner.log")
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, []byte("target"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := fmt.Sprintf("%s.%d", path, index)
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			rf, err := newRotatingFile(path, 100, 2)
			if err != nil {
				t.Fatal(err)
			}
			if err := rf.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("current"), 0o600); err != nil {
				t.Fatal(err)
			}
			if index == 2 {
				if err := os.WriteFile(path+".1", []byte("one"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err = rotateBackups(path, 2)
			if index <= 2 && err == nil {
				t.Fatal("rotation must stop at symlink")
			}
			if index > 2 && err != nil {
				t.Fatal(err)
			}
			got, err := os.Readlink(link)
			if err != nil || got != target {
				t.Fatalf("symlink changed: %q %v", got, err)
			}
			content, err := os.ReadFile(target)
			if err != nil || string(content) != "target" {
				t.Fatalf("target changed: %q %v", content, err)
			}
		})
	}
}

func TestBackupRetentionDisabled(t *testing.T) {
	for _, limits := range []struct {
		size    int64
		backups int
	}{{0, 2}, {-1, 2}, {100, 0}, {100, -1}} {
		t.Run(fmt.Sprint(limits), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "miner.log")
			if err := os.WriteFile(path+".5", []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			rf, err := newRotatingFile(path, limits.size, limits.backups)
			if err != nil {
				t.Fatal(err)
			}
			record := strings.Repeat("x", 100)
			writeLogRecord(t, rf, record)
			writeLogRecord(t, rf, record)
			if err := rf.Close(); err != nil {
				t.Fatal(err)
			}
			assertLogFiles(t, path, map[string]string{"": record + record, ".5": "keep"})
		})
	}
}

func TestNewWithFileDisabledDoesNotPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent", "miner.log")
	_, closeFn, err := New(config.LoggingSettings{Level: "info", MaxSizeBytes: 100, MaxBackups: 2}, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeFn(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("file disabled created directory: %v", err)
	}
}

func TestRotateSparseBackupsFillsLowestGap(t *testing.T) {
	for _, limit := range []int{5, int(^uint(0) >> 1)} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "miner.log")
			contents := map[string]string{path: "current", path + ".1": "one", path + ".2": "two", path + ".4": "four"}
			for name, value := range contents {
				if err := os.WriteFile(name, []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := rotateBackups(path, limit); err != nil {
				t.Fatal(err)
			}
			for suffix, want := range map[string]string{".1": "current", ".2": "one", ".3": "two", ".4": "four"} {
				got, err := os.ReadFile(path + suffix)
				if err != nil || string(got) != want {
					t.Errorf("rotation order: %s got=%q want=%q err=%v", suffix, got, want, err)
				}
			}
		})
	}
}

func TestRotationPreservesEmptyDirectoryPlaceholder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "miner.log")
	if err := os.WriteFile(path, []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".1", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rotateBackups(path, 1); err == nil {
		t.Fatal("rotation must reject directory")
	}
	if info, err := os.Lstat(path + ".1"); err != nil || !info.IsDir() {
		t.Fatalf("directory removed: %v", err)
	}
	got, err := os.ReadFile(path + ".0")
	if err != nil || string(got) != "current" {
		t.Fatalf("current log lost: %q %v", got, err)
	}
}

func TestBackupPruningPropagatesRemovalFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows removal failure uses a file handle without delete sharing")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "miner.log")
	backup := path + ".5"
	if err := os.WriteFile(backup, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	protected := dir
	mode := os.FileMode(0o500)
	if err := os.Chmod(protected, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(protected, 0o700); err != nil {
			t.Error(err)
		}
	})
	rf, err := newRotatingFile(path, 100, 2)
	if rf != nil {
		if closeErr := rf.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "remove" || pathErr.Path != backup {
		t.Fatalf("missing wrapped cleanup failure: %v", err)
	}
	got, err := os.ReadFile(backup)
	if err != nil || string(got) != "keep" {
		t.Fatalf("failed cleanup changed backup: %q %v", got, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("startup continued after failed cleanup: %v", err)
	}
}
