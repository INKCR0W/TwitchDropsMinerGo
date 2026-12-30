package i18n

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

const localeDirectory = "internal/i18n/locales"

// chinesePattern 除汉字外也匹配中文标点和全角符号
var chinesePattern = regexp.MustCompile(`[\p{Han}\x{3000}-\x{303F}\x{FF00}-\x{FFEF}]`)

type message struct {
	position     string
	text         string
	placeholders []string
}

// scanLocales 返回回退语言的全部文案，以及各语言文件的问题
func scanLocales(repository fs.FS) (map[string]message, []string, error) {
	paths, err := fs.Glob(repository, localeDirectory+"/*.json")
	if err != nil {
		return nil, nil, err
	}
	var problems []string
	languages := map[string]map[string]message{}
	for _, name := range paths {
		messages, duplicates, err := parseLocale(repository, name)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
		languages[strings.TrimSuffix(path.Base(name), ".json")] = messages
		problems = append(problems, duplicates...)
	}

	source := languages[fallbackLanguage]
	for language, messages := range languages {
		for key, found := range messages {
			report := func(format string, args ...any) {
				problems = append(problems, fmt.Sprintf("%s: %q ", found.position, key)+fmt.Sprintf(format, args...))
			}
			if strings.TrimSpace(found.text) == "" {
				report("的文案为空")
			}
			if language == fallbackLanguage {
				if chinesePattern.MatchString(found.text) {
					report("的英文文案含中文")
				}
				if _, ok := languages[defaultLanguage][key]; !ok {
					report("缺少 %s 文案", defaultLanguage)
				}
				continue
			}
			if want, ok := source[key]; !ok {
				report("在 %s 中不存在", fallbackLanguage)
			} else if !slices.Equal(found.placeholders, want.placeholders) {
				report("的占位符是 %v，%s 是 %v", found.placeholders, fallbackLanguage, want.placeholders)
			}
		}
	}
	slices.Sort(problems)
	return source, problems, nil
}

// parseLocale 逐个 token 读取，因为 json.Unmarshal 会悄悄丢弃重复的 key
func parseLocale(repository fs.FS, name string) (map[string]message, []string, error) {
	data, err := fs.ReadFile(repository, name)
	if err != nil {
		return nil, nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	position := func() string {
		return fmt.Sprintf("%s:%d", name, bytes.Count(data[:decoder.InputOffset()], []byte("\n"))+1)
	}

	messages := map[string]message{}
	namespaces := map[string]bool{}
	var problems []string
	err = readObject(decoder, func(namespace string) error {
		if namespaces[namespace] {
			problems = append(problems, fmt.Sprintf("%s: 命名空间 %q 重复", position(), namespace))
		}
		namespaces[namespace] = true
		return readObject(decoder, func(entry string) error {
			key := namespace + "." + entry
			found := message{position: position()}
			if err := decoder.Decode(&found.text); err != nil {
				return err
			}
			found.placeholders = placeholderNames(found.text)
			if _, ok := messages[key]; ok {
				problems = append(problems, fmt.Sprintf("%s: %q 重复", found.position, key))
			}
			messages[key] = found
			return nil
		})
	})
	return messages, problems, err
}

func readObject(decoder *json.Decoder, readValue func(key string) error) error {
	opening, err := decoder.Token()
	if err != nil {
		return err
	}
	if opening != json.Delim('{') {
		return fmt.Errorf("应为对象，实际是 %v", opening)
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		if err := readValue(key.(string)); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func placeholderNames(text string) []string {
	var names []string
	for _, placeholder := range placeholderPattern.FindAllString(text, -1) {
		names = append(names, strings.Trim(placeholder, "{}"))
	}
	slices.Sort(names)
	return slices.Compact(names)
}
