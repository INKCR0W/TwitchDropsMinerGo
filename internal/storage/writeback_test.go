package storage_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"twitchdropsminergo/internal/storage"
	"twitchdropsminergo/internal/storage/storagetest"
)

func TestWriteBackKeepsChangesUntilSaved(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "data.json")
	file := storage.NewWriteBack(path)
	restore := storagetest.BlockSaves(t, path)
	file.MarkChanged()
	for _, value := range []string{"first", "second"} {
		if err := file.Flush(value); err == nil {
			t.Fatal("磁盘不可写时应返回错误")
		}
	}

	restore()
	if err := file.Flush("latest"); err != nil {
		t.Fatal(err)
	}
	if saved, err := storage.LoadJSONFile(path, ""); err != nil || saved != "latest" {
		t.Fatalf("恢复后应写入最新内容: got=%q err=%v", saved, err)
	}
}

func TestWriteBackSkipsFileWithoutChanges(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "data.json")
	file := storage.NewWriteBack(path)
	assertNotWritten := func(moment string) {
		t.Helper()
		if err := file.Flush("value"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s没有改动，不应写文件: err=%v", moment, err)
		}
	}

	assertNotWritten("打开后")
	file.MarkChanged()
	if err := file.Flush("value"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	assertNotWritten("保存成功后")
}
