package storage

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestQuarantineCorruptMovesPrimaryAndBackup(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	path := filepath.Join(directory, "state.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatalf("写入主文件失败: %v", err)
	}
	if err := os.WriteFile(path+".bak", []byte("{also broken"), 0o600); err != nil {
		t.Fatalf("写入备份文件失败: %v", err)
	}

	moved, err := QuarantineCorrupt(path)
	if err != nil {
		t.Fatalf("QuarantineCorrupt 返回错误: %v", err)
	}
	if len(moved) != 2 {
		t.Fatalf("应隔离主文件与备份文件, got=%#v", moved)
	}
	for _, source := range []string{path, path + ".bak"} {
		if _, statErr := os.Stat(source); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s 应已被移走, err=%v", source, statErr)
		}
	}
	data, err := os.ReadFile(path + ".corrupt")
	if err != nil {
		t.Fatalf("读取隔离文件失败: %v", err)
	}
	if string(data) != "{broken" {
		t.Errorf("隔离文件应保留原始内容, got=%q", data)
	}
}

func TestQuarantineCorruptSkipsMissingFilesAndOverwritesStaleQuarantine(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	path := filepath.Join(directory, "state.json")
	if err := os.WriteFile(path, []byte("new garbage"), 0o600); err != nil {
		t.Fatalf("写入主文件失败: %v", err)
	}
	if err := os.WriteFile(path+".corrupt", []byte("old garbage"), 0o600); err != nil {
		t.Fatalf("写入旧隔离文件失败: %v", err)
	}

	moved, err := QuarantineCorrupt(path)
	if err != nil {
		t.Fatalf("QuarantineCorrupt 返回错误: %v", err)
	}
	if len(moved) != 1 {
		t.Fatalf("备份文件不存在时只应隔离主文件, got=%#v", moved)
	}
	data, err := os.ReadFile(path + ".corrupt")
	if err != nil {
		t.Fatalf("读取隔离文件失败: %v", err)
	}
	if string(data) != "new garbage" {
		t.Errorf("应覆盖旧的隔离文件, got=%q", data)
	}
}

func TestLoadOrQuarantineReturnsDefaultsWithQuarantinedFiles(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	for _, source := range []string{path, path + ".bak"} {
		if err := os.WriteFile(source, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	defaults := sampleState{Name: "default"}
	value, quarantine, err := LoadOrQuarantine(path, defaults)
	if err != nil || value != defaults {
		t.Fatalf("隔离后应返回默认值: value=%#v err=%v", value, err)
	}
	if quarantine == nil || quarantine.Path != path || !errors.Is(quarantine.Cause, ErrCorrupt) ||
		!slices.Equal(quarantine.Moved, []string{path + ".corrupt", path + ".bak.corrupt"}) {
		t.Fatalf("隔离结果不匹配: %+v", quarantine)
	}
}

func TestLoadOrQuarantineReportsPartialMoveOnFailure(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	for _, source := range []string{path, path + ".bak"} {
		if err := os.WriteFile(source, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 非空目录占住备份的隔离路径，使备份无法移走
	if err := os.MkdirAll(filepath.Join(path+".bak.corrupt", "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}

	_, quarantine, err := LoadOrQuarantine(path, sampleState{})
	if err == nil || quarantine != nil {
		t.Fatalf("隔离失败应返回错误: quarantine=%+v err=%v", quarantine, err)
	}
	if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), filepath.Base(path)+`.corrupt"`) {
		t.Fatalf("错误应包含损坏原因和已移走的路径: %v", err)
	}
	if moveErr, ok := errors.AsType[*os.PathError](err); !ok || moveErr.Path != path+".bak.corrupt" {
		t.Fatalf("错误应说明哪个文件为什么移不走: %v", err)
	}
}
