package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveUserFileKeepsLockedOrReadOnlyFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		block func(t *testing.T, path string)
	}{
		{"被占用", func(t *testing.T, path string) {
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = file.Close() })
		}},
		{"只读", func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o400); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "user.json")
			writeUserFiles(t, map[string]string{path: "original"})
			tc.block(t, path)

			if err := SaveUserFile(path, sampleState{}); err == nil {
				t.Error("无法覆盖时应返回错误")
			}
			assertUserFiles(t, filepath.Dir(path), "user.json")
			assertUserContent(t, path, "original")
		})
	}
}
