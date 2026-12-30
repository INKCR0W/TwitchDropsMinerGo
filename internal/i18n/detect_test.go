package i18n

import "testing"

func TestEnvironmentLanguage(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"都没有", nil, ""},
		{"LC_ALL 最优先", map[string]string{"LC_ALL": "a", "LC_MESSAGES": "b", "LANG": "c"}, "a"},
		{"其次 LC_MESSAGES", map[string]string{"LC_MESSAGES": "b", "LANG": "c"}, "b"},
		{"空值跳过", map[string]string{"LC_ALL": "", "LANG": "c"}, "c"},
		{"C 不是空值", map[string]string{"LC_ALL": "C", "LANG": "en_US.UTF-8"}, "C"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := environmentLanguage(func(name string) string { return test.env[name] })
			if got != test.want {
				t.Errorf("得到 %q，期望 %q", got, test.want)
			}
		})
	}
}

func TestMatchLanguage(t *testing.T) {
	languages := []string{"en", "pt-BR", "pt-PT", "zh-CN"}
	tests := []struct{ tag, want string }{
		{"", "zh-CN"},
		{"C", "zh-CN"},
		{"C.UTF-8", "zh-CN"},
		{"POSIX", "zh-CN"},
		{"zh_CN.UTF-8", "zh-CN"},
		{"ZH-cn", "zh-CN"},
		{"zh-TW", "zh-CN"},
		{"zh-Hant-TW", "zh-CN"},
		{"en_GB.UTF-8", "en"},
		{"en_US@euro", "en"},
		{"pt_PT.UTF-8@euro", "pt-PT"},
		{"ja-JP", "en"},
		{"enm", "en"},
		{"zha", "en"},
	}
	for _, test := range tests {
		if got := matchLanguage(test.tag, languages); got != test.want {
			t.Errorf("matchLanguage(%q) = %q，期望 %q", test.tag, got, test.want)
		}
	}
}
