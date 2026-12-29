package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestReadPrimaryOrBackupDuringPublication(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	if err := SaveJSONFile(path, sampleState{Name: "previous"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, backupPathFor(path)); err != nil {
		t.Fatal(err)
	}
	expected := sampleState{Name: "published", Count: 2}
	var reads []string
	data, source, err := readPrimaryOrBackup(path, func(name string) ([]byte, error) {
		reads = append(reads, name)
		data, err := os.ReadFile(name)
		if len(reads) == 1 {
			if name != path || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("首次读取应命中主文件轮转窗口, path=%q err=%v", name, err)
			}
			if saveErr := SaveJSONFile(path, expected); saveErr != nil {
				t.Fatal(saveErr)
			}
		}
		return data, err
	})
	if err != nil {
		t.Fatalf("发布完成后应重读主文件: %v", err)
	}
	var actual sampleState
	if err := json.Unmarshal(data, &actual); err != nil {
		t.Fatal(err)
	}
	if actual != expected || source != path {
		t.Errorf("应返回新主文件内容, got=%#v source=%q", actual, source)
	}
	if !reflect.DeepEqual(reads, []string{path, backupPathFor(path), path}) {
		t.Errorf("应在主备都缺失后重读主文件一次, got=%q", reads)
	}
}

func TestReadPrimaryOrBackupPreservesReadErrors(t *testing.T) {
	t.Parallel()
	readErr := errors.New("read failed")
	for _, tc := range []struct {
		name   string
		errors []error
	}{
		{name: "主文件读取失败", errors: []error{readErr}},
		{name: "备份读取失败", errors: []error{os.ErrNotExist, readErr}},
		{name: "三次缺失", errors: []error{os.ErrNotExist, os.ErrNotExist, os.ErrNotExist}},
		{name: "重读主文件失败", errors: []error{os.ErrNotExist, os.ErrNotExist, readErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			expectedPaths := []string{path, backupPathFor(path), path}
			calls := 0
			data, source, err := readPrimaryOrBackup(path, func(name string) ([]byte, error) {
				if calls >= len(tc.errors) {
					t.Fatalf("错误后不应继续重试, path=%q", name)
				}
				if name != expectedPaths[calls] {
					t.Errorf("读取路径不匹配, got=%q want=%q", name, expectedPaths[calls])
				}
				err := tc.errors[calls]
				calls++
				return nil, err
			})
			if err != tc.errors[len(tc.errors)-1] || data != nil || source != "" {
				t.Errorf("应原样返回最后一次读取错误, data=%q source=%q err=%v", data, source, err)
			}
			if calls != len(tc.errors) {
				t.Errorf("读取次数不匹配, got=%d want=%d", calls, len(tc.errors))
			}
		})
	}
}

func TestRestoreFromBackupReportsRemoveFailure(t *testing.T) {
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
	if err := os.WriteFile(backupPath, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := restoreFromBackup(path, backupPath)
	var removeErr *os.PathError
	if !errors.As(err, &removeErr) || removeErr.Op != "remove" || removeErr.Path != path {
		t.Fatalf("应返回阻止恢复的删除错误, got=%v", err)
	}
}

func TestLoadJSONFileFallsBackToBackup(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	backupPath := path + ".bak"

	if err := os.WriteFile(path, []byte("{invalid"), 0o644); err != nil {
		t.Fatalf("写入损坏主文件失败: %v", err)
	}

	if err := os.WriteFile(backupPath, []byte("{\"name\":\"backup\",\"count\":9}\n"), 0o644); err != nil {
		t.Fatalf("写入备份文件失败: %v", err)
	}

	state, err := LoadJSONFile(path, sampleState{Name: "default", Count: 1})
	if err != nil {
		t.Fatalf("LoadJSONFile 返回错误: %v", err)
	}

	if state.Name != "backup" || state.Count != 9 {
		t.Fatalf("未按预期回退到备份文件: %#v", state)
	}
}

func TestLoadJSONFilePreservesBackupReadError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	backupPath := backupPathFor(path)
	if err := os.Mkdir(backupPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupPath, "sentinel"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	actual, err := LoadJSONFile(path, sampleState{Name: "default"})
	if actual != (sampleState{}) || err == nil || errors.Is(err, ErrCorrupt) {
		t.Errorf("备份读取失败应返回非损坏错误和零值, got=%#v err=%v", actual, err)
	}
	var readErr *os.PathError
	if !errors.As(err, &readErr) || readErr.Path != backupPath {
		t.Errorf("应保留备份的路径读取错误, got=%v", err)
	}
	var parseErr *json.SyntaxError
	if !errors.As(err, &parseErr) || !strings.Contains(err.Error(), strconv.Quote(path)) {
		t.Errorf("应保留主文件解析错误与路径, got=%v", err)
	}
}

func TestLoadJSONFilePreservesCorruptParseErrors(t *testing.T) {
	t.Parallel()
	for _, backup := range []string{"", `{"count":"invalid"}`} {
		t.Run(backup, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
				t.Fatal(err)
			}
			if backup != "" {
				if err := os.WriteFile(backupPathFor(path), []byte(backup), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			actual, err := LoadJSONFile(path, sampleState{Name: "default"})
			if actual != (sampleState{}) || !errors.Is(err, ErrCorrupt) {
				t.Errorf("无有效备份应返回损坏错误和零值, got=%#v err=%v", actual, err)
			}
			var primaryErr *json.SyntaxError
			if !errors.As(err, &primaryErr) || !strings.Contains(err.Error(), strconv.Quote(path)) {
				t.Errorf("应保留主文件解析错误与路径, got=%v", err)
			}
			if backup != "" {
				var backupErr *json.UnmarshalTypeError
				if !errors.As(err, &backupErr) || !strings.Contains(err.Error(), strconv.Quote(backupPathFor(path))) {
					t.Errorf("应保留备份解析错误与路径, got=%v", err)
				}
			}
		})
	}
}
