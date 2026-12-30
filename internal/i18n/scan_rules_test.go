package i18n

import (
	"strings"
	"testing"
	"testing/fstest"
)

const (
	sampleEnglish = `{"demo": {
"plain": "plain",
"failed": "failed: {error}"
}}`
	sampleChinese = `{"demo": {
"plain": "普通",
"failed": "失败: {error}"
}}`
	// sampleUsage 用掉全部示例 key，让每个用例只剩自己要验证的问题
	sampleUsage = `package demo

import "twitchdropsminergo/internal/i18n"

var errPlain = i18n.Error("demo.plain")

func use(err error) error { return i18n.Error("demo.failed", "error", err) }
`
)

func scanSample(t *testing.T, files map[string]string) []string {
	t.Helper()
	repository := fstest.MapFS{}
	for name, content := range map[string]string{
		localeDirectory + "/en.json":    sampleEnglish,
		localeDirectory + "/zh-CN.json": sampleChinese,
		"use.go":                        sampleUsage,
	} {
		repository[name] = &fstest.MapFile{Data: []byte(content)}
	}
	for name, content := range files {
		repository[name] = &fstest.MapFile{Data: []byte(content)}
	}
	problems, err := scanRepository(repository)
	if err != nil {
		t.Fatal(err)
	}
	return problems
}

func assertProblems(t *testing.T, got []string, want ...string) {
	t.Helper()
	matched := len(got) == len(want)
	for i := 0; matched && i < len(want); i++ {
		matched = strings.HasPrefix(got[i], want[i])
	}
	if !matched {
		t.Errorf("得到问题:\n%s\n期望开头依次为:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestScanSourceRules(t *testing.T) {
	tests := []struct {
		name      string
		statement string
		want      string
	}{
		{"合法调用", `i18n.T("demo.failed", "error", err)`, ""},
		{"key 不存在", `i18n.T("demo.missing")`, `key "demo.missing" 不存在`},
		{"缺少参数", `i18n.Error("demo.failed")`, `"demo.failed" 的参数是 []`},
		{"多余参数", `i18n.T("demo.plain", "error", err)`, `"demo.plain" 的参数是 [error]`},
		{"参数名写错", `i18n.T("demo.failed", "err", err)`, `"demo.failed" 的参数是 [err]`},
		{"参数名重复", `i18n.T("demo.failed", "error", err, "error", err)`, `"demo.failed" 的参数是 [error error]`},
		{"参数不成对", `i18n.T("demo.failed", "error")`, `"demo.failed" 的参数必须逐个`},
		{"参数展开", `i18n.T("demo.failed", args...)`, `"demo.failed" 的参数必须逐个`},
		{"参数名是变量", `i18n.T("demo.failed", key, err)`, `"demo.failed" 的参数名必须`},
		{"变量 key", `i18n.T(key)`, ""},
		{"变量 key 带参数", `i18n.T(key, "error", err)`, `key 不是字面量时不能带参数`},
		{"拼接的 key", `i18n.T("login finished " + key)`, `key 不能拼接`},
		{"拼接的 key 带参数", `i18n.Error("demo." + key, "error", err)`, `key 不能拼接`},
		{"经变量传递的 key", `key = "demo.plain"`, ""},
		{"经变量传递的 key 需要参数", `key = "demo.failed"`, `"demo.failed" 需要参数 [error]`},

		{"日志用已有 key", `logger.Warn("demo.plain", "error", err)`, ""},
		{"日志 key 需要参数", `logger.Warn("demo.failed")`, `"demo.failed" 需要参数 [error]`},
		{"日志直接写文案", `logger.Debug("oops")`, `日志消息 "oops" 不是已有的 key`},
		{"带 ctx 的日志", `s.logger.InfoContext(ctx, "oops")`, `日志消息 "oops" 不是已有的 key`},
		{"带级别的日志", `slog.Log(ctx, level, "oops")`, `日志消息 "oops" 不是已有的 key`},
		{"带字段的日志", `s.logger.With("a", 1).Error("oops")`, `日志消息 "oops" 不是已有的 key`},
		{"日志消息是变量", `logger.Error(key)`, ""},
		{"其他类型的同名方法", `t.Error("oops")`, ""},
		{"取错误文字", `key = err.Error()`, ""},

		{"中文字符串", `key = "中"`, `字符串含中文 "中"`},
		{"转义的中文", `key = "\u4e2d"`, `字符串含中文 "中"`},
		{"中文标点", `key = "；"`, `字符串含中文 "；"`},
		{"中文注释", `key = "" // 中`, ""},
		{"errors.New", `err = errors.New("")`, `不能使用 errors.New`},
		{"换名导入的 errors.New", `err = stderrors.New("")`, `不能使用 errors.New`},
		{"只拼接的 Errorf", `err = fmt.Errorf("%[1]s: %-5.2f %+v 100%%: %w", key, err)`, ""},
		{"状态码 Errorf", `err = fmt.Errorf("%s: HTTP %d", key, 500)`, ""},
		{"含文案的 Errorf", `err = fmt.Errorf("read %s: %w", key, err)`, `直接写了文案 "read %s: %w"`},
		{"拼接出的 Errorf", `err = fmt.Errorf(key + ": bad %w", err)`, `直接写了文案 ": bad %w"`},
		{"Errorf 的参数含文案", `err = fmt.Errorf("%s: %w", "read", err)`, `直接写了文案 "read"`},
		{"终端输出文案", `fmt.Fprintln(w, "login finished")`, `直接写了文案 "login finished"`},
		{"终端格式化输出文案", `fmt.Printf("user %s\n", key)`, `直接写了文案 "user %s\n"`},
		{"终端输出译文", `fmt.Fprintf(w, "%s: %v\n", i18n.T("demo.plain"), err)`, ""},
		{"生成内部字符串", `key = fmt.Sprintf("id-%d", 1)`, ""},
		{"panic 文案", `panic("bad state")`, `直接写了文案 "bad state"`},
		{"panic 错误", `panic(err)`, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := `package demo
import ("errors"; stderrors "errors"; "fmt"; "log/slog"; "twitchdropsminergo/internal/i18n")
func demo() {
	` + test.statement + `
}`
			got := scanSample(t, map[string]string{"a/demo.go": source})
			if test.want == "" {
				assertProblems(t, got)
				return
			}
			assertProblems(t, got, "a/demo.go:4: "+test.want)
		})
	}
}

func TestScanReportsEveryProblem(t *testing.T) {
	got := scanSample(t, map[string]string{
		"a/a.go": "package a\nvar x = \"中\"\nvar y = \"文\"\n",
		"b/b.go": "package b\nvar z = \"字\"\n",
	})
	assertProblems(t, got, "a/a.go:2: ", "a/a.go:3: ", "b/b.go:2: ")
}

func TestScanSkipsTestCode(t *testing.T) {
	source := "package a\nvar x = \"中\"\n"
	assertProblems(t, scanSample(t, map[string]string{
		"a/a_test.go":                        source,
		"internal/gql/gqltest/a.go":          source,
		"internal/storage/storagetest/a.go":  source,
		".hidden/a.go":                       source,
		"internal/storage/storagetest2/a.go": source,
	}), "internal/storage/storagetest2/a.go:2: ")
}

func TestScanReportsUnusedKeys(t *testing.T) {
	assertProblems(t, scanSample(t, map[string]string{"use.go": "package demo\n"}),
		localeDirectory+"/en.json:3: 没有任何地方使用 \"demo.failed\"",
		localeDirectory+"/en.json:2: 没有任何地方使用 \"demo.plain\"")
}

func TestScanLocaleRules(t *testing.T) {
	const directory = localeDirectory + "/"
	tests := []struct {
		name    string
		file    string
		content string
		want    string
	}{
		{"其他语言可以缺条目", "fr.json", `{"demo": {"plain": "simple"}}`, ""},
		{"其他语言多出条目", "fr.json", `{"demo": {"extra": "x"}}`, `fr.json:1: "demo.extra" 在 en 中不存在`},
		{"占位符不一致", "fr.json", `{"demo": {"failed": "{err}"}}`, `fr.json:1: "demo.failed" 的占位符是 [err]`},
		{"文案为空", "fr.json", `{"demo": {"plain": " "}}`, `fr.json:1: "demo.plain" 的文案为空`},
		{"条目重复", "fr.json", "{\"demo\": {\"plain\": \"a\",\n\"plain\": \"b\"}}", `fr.json:2: "demo.plain" 重复`},
		{"命名空间重复", "fr.json", "{\"demo\": {},\n\"demo\": {}}", `fr.json:2: 命名空间 "demo" 重复`},
		{"zh-CN 缺条目", "zh-CN.json", `{"demo": {"plain": "普通"}}`, `en.json:3: "demo.failed" 缺少 zh-CN 文案`},
		{"en 含中文", "en.json", strings.Replace(sampleEnglish, `"plain",`, `"普通",`, 1), `en.json:2: "demo.plain" 的英文文案含中文`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := scanSample(t, map[string]string{directory + test.file: test.content})
			if test.want == "" {
				assertProblems(t, got)
				return
			}
			assertProblems(t, got, directory+test.want)
		})
	}
}
