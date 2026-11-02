package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type sampleState struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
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
