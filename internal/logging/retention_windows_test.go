package logging

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestBackupPruningPropagatesWindowsRemovalFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "miner.log")
	backup := path + ".5"
	if err := os.WriteFile(backup, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(backup)
	if err != nil {
		t.Fatal(err)
	}
	// 禁止删除共享，以真实文件句柄稳定触发备份清理失败
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := windows.CloseHandle(handle); err != nil {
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
