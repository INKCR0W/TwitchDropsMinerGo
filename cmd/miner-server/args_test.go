package main

import (
	"os"
	"strings"
	"testing"

	"twitchdropsminergo/internal/i18n"
)

func TestHelpListsOptionsWithoutStarting(t *testing.T) {
	restoreLanguage(t)
	t.Chdir(t.TempDir())
	for _, language := range i18n.Languages() {
		i18n.Select(language)
		output := captureOutput(t, &os.Stdout, func() {
			if code := run([]string{"-h"}); code != 0 {
				t.Errorf("%s: 查看帮助应返回 0, got=%d", language, code)
			}
		})
		for _, option := range []string{"-runtime-dir", "-login", "-healthcheck", i18n.T("cli.flag_login")} {
			if !strings.Contains(output, option) {
				t.Errorf("%s: 帮助缺少 %q:\n%s", language, option, output)
			}
		}
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Errorf("查看帮助不应创建文件: %v, err=%v", entries, err)
	}
}
