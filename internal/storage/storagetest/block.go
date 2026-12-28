// Package storagetest 为使用 JSON 存储的测试模拟磁盘故障
package storagetest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// BlockSaves 使 path 之后的保存失败并保持主文件原样，返回的函数恢复保存
func BlockSaves(t *testing.T, path string) func() {
	t.Helper()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 替换主文件前要先删掉旧备份，非空目录删不掉
	backup := path + ".bak"
	if err := os.Mkdir(backup, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "blocker"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.RemoveAll(backup); err != nil {
			t.Fatal(err)
		}
	}
}
