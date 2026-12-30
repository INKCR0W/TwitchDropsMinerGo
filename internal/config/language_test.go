package config

import (
	"path/filepath"
	"strings"
	"testing"

	"twitchdropsminergo/internal/i18n"
)

func TestLoadNormalizesLanguage(t *testing.T) {
	t.Parallel()

	for content, want := range map[string]string{
		`{}`:                      "auto",
		`{"language": ""}`:        "auto",
		`{"language": " AUTO "}`:  "auto",
		`{"language": "EN"}`:      "en",
		`{"language": " zh-cn "}`: "zh-CN",
	} {
		t.Run(content, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "settings.json")
			writeFiles(t, map[string][]byte{path: []byte(content)})
			settings, err := Load(path)
			if err != nil || settings.Language != want {
				t.Fatalf("language 应为 %q, 实际 %q, err=%v", want, settings.Language, err)
			}
		})
	}
}

func TestLoadRejectsUnknownLanguageAndListsChoices(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	writeFiles(t, map[string][]byte{path: []byte(`{"language": " klingon "}`)})
	_, err := Load(path)
	if err == nil {
		t.Fatal("不认识的 language 应返回错误")
	}
	for _, want := range append(i18n.Languages(), `"klingon"`, i18n.Auto) {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误应包含 %s: %v", want, err)
		}
	}
}
