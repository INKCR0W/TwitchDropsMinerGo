package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

type sampleState struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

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
	err := saveJSONFile(path, expected, func(directory string) error {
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
		t.Fatalf("发布后的同步失败不应触发调用方回滚, got=%v", err)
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
	if record["level"] != "WARN" || record["msg"] != "JSON 文件已替换，目录同步失败，断电持久性未确认" || record["path"] != path || record["directory"] != filepath.Dir(path) || record["error"] != syncErr.Error() {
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

type nestedDefaultsState struct {
	Name    string                    `json:"name"`
	Count   int                       `json:"count"`
	Entries map[string]map[string]int `json:"entries"`
	Items   []map[string]int          `json:"items"`
	Child   *sampleState              `json:"child"`
}

func newNestedDefaults() nestedDefaultsState {
	return nestedDefaultsState{
		Name: "default", Count: 7,
		Entries: map[string]map[string]int{"seed": {"value": 1}},
		Items:   []map[string]int{{"value": 2}},
		Child:   &sampleState{Name: "child", Count: 3},
	}
}

func TestLoadJSONFileBackupDoesNotRetainPartialPrimary(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	primary := `{"entries":{"leaked":{"value":99}},"items":[{"value":99}],"child":{"name":"leaked"},"count":"invalid"}`
	if err := os.WriteFile(path, []byte(primary), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".bak", []byte(`{"entries":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	defaults := newNestedDefaults()
	actual, err := LoadJSONFile(path, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, newNestedDefaults()) {
		t.Errorf("备份应只叠加原始默认值, got=%#v", actual)
	}
	if !reflect.DeepEqual(defaults, newNestedDefaults()) {
		t.Errorf("失败解码不应改动默认值, got=%#v", defaults)
	}
}

func TestJSONFileLoadIsolatesDefaultsAndRepeatedLoads(t *testing.T) {
	t.Parallel()
	for _, data := range []string{"", `{}`, `{"name":"loaded","items":[{"value":9}],"child":{"count":8}}`} {
		t.Run(data, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if data != "" {
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			defaults := newNestedDefaults()
			file := NewJSONFile(path, defaults)
			first, err := file.Load()
			if err != nil {
				t.Fatal(err)
			}
			expected := newNestedDefaults()
			if data != "" && data != `{}` {
				expected.Name = "loaded"
				expected.Items[0]["value"] = 9
				expected.Child.Count = 8
			}
			if !reflect.DeepEqual(first, expected) {
				t.Fatalf("缺省字段应保留默认值, got=%#v", first)
			}
			first.Entries["seed"]["value"] = 100
			first.Items[0]["value"] = 100
			first.Child.Name = "changed"
			second, err := file.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(second, expected) {
				t.Errorf("多次 Load 不应共享引用, got=%#v", second)
			}
			if !reflect.DeepEqual(defaults, newNestedDefaults()) {
				t.Errorf("Load 及结果变更不应改动默认值, got=%#v", defaults)
			}
		})
	}
}

func TestLoadJSONFilePreservesNilAndEmptyDefaults(t *testing.T) {
	t.Parallel()
	type collections struct {
		NilMap     map[string]int `json:"nil_map"`
		EmptyMap   map[string]int `json:"empty_map"`
		NilSlice   []int          `json:"nil_slice"`
		EmptySlice []int          `json:"empty_slice"`
	}
	defaults := collections{EmptyMap: map[string]int{}, EmptySlice: []int{}}
	actual, err := LoadJSONFile(filepath.Join(t.TempDir(), "missing.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, defaults) {
		t.Fatalf("默认集合的 nil/空值应保持, got=%#v", actual)
	}
}

var errDefaultsCodec = errors.New("defaults codec failure")

type marshalFailingDefaults struct{}

func (marshalFailingDefaults) MarshalJSON() ([]byte, error) {
	return nil, errDefaultsCodec
}

type unmarshalFailingDefaults struct{}

func (*unmarshalFailingDefaults) UnmarshalJSON([]byte) error {
	return errDefaultsCodec
}

func TestLoadJSONFilePropagatesDefaultsCodecErrors(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing.json")
	_, marshalErr := LoadJSONFile(path, marshalFailingDefaults{})
	_, unmarshalErr := LoadJSONFile(path, unmarshalFailingDefaults{})
	for _, err := range []error{marshalErr, unmarshalErr} {
		if !errors.Is(err, errDefaultsCodec) {
			t.Errorf("应保留默认值编解码错误, got=%v", err)
		}
		if errors.Is(err, ErrCorrupt) {
			t.Errorf("默认值编解码错误不应标记为文件损坏, got=%v", err)
		}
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
