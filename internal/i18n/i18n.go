// Package i18n 按语义 key 提供当前语言的文案
package i18n

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
)

// Auto 表示跟随系统语言
const Auto = "auto"

const (
	defaultLanguage  = "zh-CN"
	fallbackLanguage = "en"
)

var placeholderPattern = regexp.MustCompile(`\{\w+\}`)

var (
	locales = mustLoadLocales(localeFiles)
	current atomic.Pointer[locale]
)

func init() {
	setLanguage(defaultLanguage)
}

// Languages 返回已有的语言标识，按字母排序
func Languages() []string {
	return slices.Sorted(maps.Keys(locales))
}

// Normalize 返回语言设置的规范写法，空值视为 Auto，不认识时返回 false
func Normalize(setting string) (string, bool) {
	if setting == "" {
		return Auto, true
	}
	for _, language := range append(Languages(), Auto) {
		if strings.EqualFold(setting, language) {
			return language, true
		}
	}
	return "", false
}

// Select 设置进程语言，可与读取并发调用
func Select(setting string) {
	language, _ := Normalize(setting)
	if language == Auto {
		setting = systemLanguage()
	}
	setLanguage(matchLanguage(setting, Languages()))
}

// T 返回当前语言的文案，args 是交替的占位符名和值；找不到 key 时返回 key 本身
//
// 包级变量初始化早于 Select，不能在其中调用，包级错误用 Error
func T(key string, args ...any) string {
	text, ok := lookup(key)
	if !ok {
		return key
	}
	return render(text, args)
}

func setLanguage(language string) {
	selected := locales[language]
	current.Store(&selected)
}

func lookup(key string) (string, bool) {
	text, ok := (*current.Load())[key]
	return text, ok
}

func render(text string, args []any) string {
	return placeholderPattern.ReplaceAllStringFunc(text, func(placeholder string) string {
		name := strings.Trim(placeholder, "{}")
		for i := 0; i+1 < len(args); i += 2 {
			if args[i] == name {
				return fmt.Sprint(args[i+1])
			}
		}
		return placeholder
	})
}
