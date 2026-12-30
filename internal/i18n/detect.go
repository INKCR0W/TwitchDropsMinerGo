package i18n

import "strings"

// environmentLanguage 按 POSIX 的优先级返回第一个非空的语言变量
func environmentLanguage(getenv func(string) string) string {
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if value := getenv(name); value != "" {
			return value
		}
	}
	return ""
}

// matchLanguage 从 languages 中选出最接近 tag 的语言，tag 可以是 zh_CN.UTF-8 这样的系统写法
func matchLanguage(tag string, languages []string) string {
	tag, _, _ = strings.Cut(tag, ".")
	tag, _, _ = strings.Cut(tag, "@")
	tag = strings.ReplaceAll(tag, "_", "-")
	if tag == "" || tag == "C" || tag == "POSIX" {
		return defaultLanguage
	}

	for _, language := range languages {
		if strings.EqualFold(tag, language) {
			return language
		}
	}
	for _, language := range languages {
		if strings.EqualFold(primaryLanguage(tag), primaryLanguage(language)) {
			return language
		}
	}
	return fallbackLanguage
}

func primaryLanguage(tag string) string {
	primary, _, _ := strings.Cut(tag, "-")
	return primary
}
