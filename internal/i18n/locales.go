package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"strings"
)

//go:embed locales/*.json
var localeFiles embed.FS

// locale 是展平后的文案，形如 "config.read_failed"，缺少的条目已用回退语言补齐
type locale map[string]string

func mustLoadLocales(files fs.FS) map[string]locale {
	loaded, err := loadLocales(files)
	if err != nil {
		panic(err)
	}
	return loaded
}

func loadLocales(files fs.FS) (map[string]locale, error) {
	paths, err := fs.Glob(files, "locales/*.json")
	if err != nil {
		return nil, err
	}

	loaded := make(map[string]locale, len(paths))
	for _, name := range paths {
		messages, err := readLocale(files, name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		loaded[strings.TrimSuffix(path.Base(name), ".json")] = messages
	}
	for _, required := range []string{defaultLanguage, fallbackLanguage} {
		if _, ok := loaded[required]; !ok {
			return nil, fmt.Errorf("%s: %w", required, fs.ErrNotExist)
		}
	}

	for language, messages := range loaded {
		merged := maps.Clone(loaded[fallbackLanguage])
		maps.Copy(merged, messages)
		loaded[language] = merged
	}
	return loaded, nil
}

func readLocale(files fs.FS, name string) (locale, error) {
	data, err := fs.ReadFile(files, name)
	if err != nil {
		return nil, err
	}
	var namespaces map[string]map[string]string
	if err := json.Unmarshal(data, &namespaces); err != nil {
		return nil, err
	}

	messages := locale{}
	for namespace, entries := range namespaces {
		for key, text := range entries {
			messages[namespace+"."+key] = text
		}
	}
	return messages, nil
}
