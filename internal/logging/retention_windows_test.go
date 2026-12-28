package logging

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

func TestBackupPruningPropagatesWindowsRemovalFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "miner.log")
	backup := path + ".5"
	if err := os.WriteFile(backup, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	openShared(t, backup, shareWithoutDelete)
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

// shareWithoutDelete 使文件在句柄关闭前无法改名或删除
const shareWithoutDelete = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE

func openShared(t *testing.T, path string, shareMode uint32) (closeHandle func()) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, shareMode,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	closeHandle = sync.OnceFunc(func() {
		if err := windows.CloseHandle(handle); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(closeHandle)
	return closeHandle
}
