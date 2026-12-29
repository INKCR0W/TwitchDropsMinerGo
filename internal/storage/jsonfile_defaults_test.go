package storage

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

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
