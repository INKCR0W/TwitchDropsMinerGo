package i18n

import (
	"io/fs"
	"slices"
	"sync"
	"testing"
	"testing/fstest"
)

// useLocales 换上测试自己的语言数据，会改动全局状态，调用它的测试不能 t.Parallel
func useLocales(t *testing.T, contents map[string]string) {
	t.Helper()
	loaded, err := loadLocales(localeFS(contents))
	if err != nil {
		t.Fatalf("加载测试语言失败: %v", err)
	}
	previousLocales, previousCurrent := locales, current.Load()
	t.Cleanup(func() {
		locales = previousLocales
		current.Store(previousCurrent)
	})
	locales = loaded
	setLanguage(defaultLanguage)
}

func localeFS(contents map[string]string) fs.FS {
	files := fstest.MapFS{}
	for language, content := range contents {
		files["locales/"+language+".json"] = &fstest.MapFile{Data: []byte(content)}
	}
	return files
}

func useSampleLocales(t *testing.T) {
	t.Helper()
	useLocales(t, map[string]string{
		"en": `{"demo": {
			"hello": "hello",
			"only_en": "only {name}",
			"pair": "{first} then {second}",
			"failed": "failed: {error}"
		}}`,
		"zh-CN": `{"demo": {
			"hello": "你好",
			"pair": "{second} 之前是 {first}",
			"failed": "失败: {error}"
		}}`,
		"fr": `{}`,
	})
}

func TestTranslateFollowsSelectedLanguage(t *testing.T) {
	useSampleLocales(t)

	steps := []struct{ setting, want string }{
		{"en", "hello"},
		{"ZH-cn", "你好"},
		{"fr", "hello"},
	}
	if got := T("demo.hello"); got != "你好" {
		t.Errorf("未选择语言时得到 %q", got)
	}
	for _, step := range steps {
		Select(step.setting)
		if got := T("demo.hello"); got != step.want {
			t.Errorf("Select(%q) 后得到 %q，期望 %q", step.setting, got, step.want)
		}
	}
}

func TestTranslateRendersPlaceholders(t *testing.T) {
	useSampleLocales(t)

	var nilError *pointerError
	tests := []struct {
		name string
		key  string
		args []any
		want string
	}{
		{"按名字而不是顺序填入", "demo.pair", []any{"first", 1, "second", "b"}, "b 之前是 1"},
		{"值里的占位符不再替换", "demo.pair", []any{"first", "{second}", "second", "{first}"}, "{first} 之前是 {second}"},
		{"缺少的值保留占位符", "demo.pair", []any{"first", "a"}, "{second} 之前是 a"},
		{"只有名字没有值", "demo.pair", []any{"first", "a", "second"}, "{second} 之前是 a"},
		{"缺少的条目回退到英文", "demo.only_en", []any{"name", "x"}, "only x"},
		{"未知 key 原样返回", "demo.unknown", []any{"name", "x"}, "demo.unknown"},
		{"nil 值", "demo.failed", []any{"error", nil}, "失败: <nil>"},
		{"nil 指针错误", "demo.failed", []any{"error", nilError}, "失败: <nil>"},
		{"名字不可比较", "demo.pair", []any{[]int{1}, "a"}, "{second} 之前是 {first}"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := T(test.key, test.args...); got != test.want {
				t.Errorf("得到 %q，期望 %q", got, test.want)
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	useSampleLocales(t)

	tests := []struct {
		setting string
		want    string
		ok      bool
	}{
		{"", Auto, true},
		{"AUTO", Auto, true},
		{"zh-cn", "zh-CN", true},
		{"EN", "en", true},
		{"zh", "", false},
		{"xx", "", false},
	}
	for _, test := range tests {
		if got, ok := Normalize(test.setting); got != test.want || ok != test.ok {
			t.Errorf("Normalize(%q) = %q, %v，期望 %q, %v", test.setting, got, ok, test.want, test.ok)
		}
	}
	if got := Languages(); !slices.Equal(got, []string{"en", "fr", "zh-CN"}) {
		t.Errorf("Languages() = %v", got)
	}
}

func TestSelectIsSafeDuringReads(t *testing.T) {
	useSampleLocales(t)

	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for range 200 {
				if got := T("demo.hello"); got != "hello" && got != "你好" {
					t.Errorf("得到 %q", got)
				}
			}
		})
	}
	for range 100 {
		Select("en")
		Select("zh-CN")
	}
	readers.Wait()
}

func TestLoadLocalesRejectsBrokenFiles(t *testing.T) {
	tests := map[string]map[string]string{
		"不是 JSON": {"en": `{`, "zh-CN": `{}`},
		"文案不是字符串": {"en": `{"demo": {"hello": 1}}`, "zh-CN": `{}`},
		"缺少默认语言":  {"en": `{}`},
		"缺少回退语言":  {"zh-CN": `{}`},
	}
	for name, contents := range tests {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("没有 panic")
				}
			}()
			mustLoadLocales(localeFS(contents))
		})
	}
}
