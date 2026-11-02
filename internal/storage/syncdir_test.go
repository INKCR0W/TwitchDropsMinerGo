//go:build !windows

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncDirReturnsOpenFailure(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing")
	err := syncDir(path)
	var openErr *os.PathError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &openErr) || openErr.Path != path {
		t.Fatalf("应保留目录打开错误, got=%v", err)
	}
}

func TestSyncDirectoryFileReturnsSyncFailure(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	err = syncDirectoryFile(dir)
	var syncErr *os.PathError
	if !errors.As(err, &syncErr) || syncErr.Path != path {
		t.Fatalf("应保留目录同步错误, got=%v", err)
	}
}
