package i18n

import "golang.org/x/sys/windows"

// systemLanguage 返回系统显示语言，读取失败时视为检测不到
func systemLanguage() string {
	languages, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME)
	if err != nil || len(languages) == 0 {
		return ""
	}
	return languages[0]
}
