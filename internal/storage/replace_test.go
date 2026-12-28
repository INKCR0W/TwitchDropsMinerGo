package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplaceWithBackupKeepsCurrentContentAfterFailure(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "state.json")
	current := []byte(`{"name":"current"}`)
	if err := os.WriteFile(path, current, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupPathFor(path), []byte(`{"name":"stale"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceWithBackup(filepath.Join(directory, "missing.tmp"), path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("应返回替换错误, got=%v", err)
	}
	if actual, err := os.ReadFile(path); err != nil || !bytes.Equal(actual, current) {
		t.Errorf("替换失败应恢复最近一次内容而不是更早的备份, got=%q err=%v", actual, err)
	}
}

func TestReplaceFromTempRestoresBackupAfterReplacementFailure(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "state.json")
	backupPath := backupPathFor(path)
	backup := []byte(`{"name":"previous"}`)
	if err := os.WriteFile(backupPath, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(directory, "missing.tmp")
	err := replaceFromTemp(tempPath, path, backupPath)
	var renameErr *os.LinkError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &renameErr) || renameErr.Old != tempPath || renameErr.New != path {
		t.Fatalf("恢复成功仍应返回原始替换错误, got=%v", err)
	}
	actual, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, backup) {
		t.Errorf("应恢复原始备份内容, got=%q", actual)
	}
	if _, err := os.Stat(backupPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("恢复成功应将备份移回主文件, got=%v", err)
	}
}

func TestReplaceFromTempReportsReplacementAndRestoreFailures(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "state.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "blocker"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	backupPath := backupPathFor(path)
	backup := []byte(`{"name":"previous"}`)
	if err := os.WriteFile(backupPath, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	removeErr := os.Remove(path)
	var expectedRemoveErr *os.PathError
	if !errors.As(removeErr, &expectedRemoveErr) {
		t.Fatalf("非空目录应阻止恢复前删除, got=%v", removeErr)
	}
	tempPath := filepath.Join(directory, "missing.tmp")
	err := replaceFromTemp(tempPath, path, backupPath)
	var renameErr *os.LinkError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &renameErr) || renameErr.Old != tempPath || renameErr.New != path {
		t.Errorf("应保留原始替换错误链, got=%v", err)
	}
	var restoreErr *os.PathError
	if !errors.Is(err, expectedRemoveErr.Err) || !errors.As(err, &restoreErr) || restoreErr.Op != "remove" || restoreErr.Path != path {
		t.Errorf("应保留恢复时的删除错误链, got=%v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "恢复 JSON 备份失败") {
		t.Errorf("应说明备份恢复失败, got=%v", err)
	}
	actual, readErr := os.ReadFile(backupPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(actual, backup) {
		t.Errorf("恢复失败应保留备份内容, got=%q", actual)
	}
}

func TestSaveJSONFileSucceedsWhenOldBackupCannotBeRemoved(t *testing.T) {
	// 非空目录能改名成备份却删不掉，相当于旧备份被其他程序占用
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.MkdirAll(filepath.Join(path, "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := SaveJSONFile(path, map[string]int{"minutes": 7}); err != nil {
		t.Fatalf("新内容已写进主文件，不应报告保存失败: %v", err)
	}
	saved, err := LoadJSONFile(path, map[string]int{})
	if err != nil || saved["minutes"] != 7 {
		t.Fatalf("主文件应是新内容: %v err=%v", saved, err)
	}
}
