package storage

import (
	"path/filepath"
	"testing"
)

func TestSyncDirSkipsUnsupportedWindowsDirectorySync(t *testing.T) {
	t.Parallel()
	if err := syncDir(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("Windows 应跳过不支持的目录同步, got=%v", err)
	}
}
