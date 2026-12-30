package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

type sampleState struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func TestSaveJSONFileWarnsAfterDirectorySyncFailure(t *testing.T) {
	var output bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	path := filepath.Join(t.TempDir(), "state.json")
	if err := SaveJSONFile(path, sampleState{Name: "previous", Count: 1}); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	expected := sampleState{Name: "published", Count: 2}
	syncErr := errors.New("directory sync failed")
	calls := 0
	err := saveJSONFile(path, expected, replaceWithBackup, func(directory string) error {
		calls++
		if directory != filepath.Dir(path) {
			t.Errorf("同步目录不匹配, got=%q", directory)
		}
		actual, err := LoadJSONFile(path, sampleState{})
		if err != nil || actual != expected {
			t.Errorf("目录同步前应已发布新 JSON, got=%#v err=%v", actual, err)
		}
		if _, err := os.Stat(backupPathFor(path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("目录同步前应已清理备份, got=%v", err)
		}
		return syncErr
	})
	if err != nil {
		t.Fatalf("新内容已写进主文件，目录同步失败不应算保存失败, got=%v", err)
	}
	if calls != 1 {
		t.Errorf("应同步目录一次, got=%d", calls)
	}
	actual, err := LoadJSONFile(path, sampleState{})
	if err != nil || actual != expected {
		t.Errorf("目录同步失败应保留新 JSON, got=%#v err=%v", actual, err)
	}
	lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("应恰好记录一条警告, got=%s", output.String())
	}
	var record map[string]any
	if err := json.Unmarshal(lines[0], &record); err != nil {
		t.Fatal(err)
	}
	if record["level"] != "WARN" || record["msg"] != "storage.sync_directory_failed" || record["path"] != path || record["directory"] != filepath.Dir(path) || record["error"] != syncErr.Error() {
		t.Errorf("警告应说明发布状态、持久性和原始错误, got=%s", output.String())
	}
}

func TestSaveJSONFileSuccessfulDirectorySyncIsQuiet(t *testing.T) {
	var output bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	path := filepath.Join(t.TempDir(), "state.json")
	for _, name := range []string{"previous", "published"} {
		if err := SaveJSONFile(path, sampleState{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	actual, err := LoadJSONFile(path, sampleState{})
	if err != nil || actual.Name != "published" {
		t.Errorf("正常保存应保留最后一次 JSON, got=%#v err=%v", actual, err)
	}
	if output.Len() != 0 {
		t.Errorf("正常目录同步不应记录警告, got=%s", output.String())
	}
}

func TestJSONFileLoadAndSave(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	file := NewJSONFile(path, sampleState{Name: "default", Count: 1})

	state, err := file.Load()
	if err != nil {
		t.Fatalf("首次 Load 返回错误: %v", err)
	}

	if state.Name != "default" || state.Count != 1 {
		t.Fatalf("默认值不匹配: %#v", state)
	}

	expected := sampleState{Name: "saved", Count: 2}
	if err := file.Save(expected); err != nil {
		t.Fatalf("Save 返回错误: %v", err)
	}

	actual, err := file.Load()
	if err != nil {
		t.Fatalf("再次 Load 返回错误: %v", err)
	}

	if actual != expected {
		t.Fatalf("Load 结果不匹配: %#v", actual)
	}
}

func TestMarshalJSONFileMatchesSavedBytes(t *testing.T) {
	t.Parallel()

	value := map[string]any{"b": 2, "a": 1}

	path := filepath.Join(t.TempDir(), "data.json")
	if err := SaveJSONFile(path, value); err != nil {
		t.Fatalf("SaveJSONFile 返回错误: %v", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取落盘文件失败: %v", err)
	}

	marshalled, err := MarshalJSONFile(value)
	if err != nil {
		t.Fatalf("MarshalJSONFile 返回错误: %v", err)
	}

	if !bytes.Equal(marshalled, saved) {
		t.Fatalf("MarshalJSONFile 字节与落盘不一致:\n序列化=%q\n落盘=%q", marshalled, saved)
	}
}
