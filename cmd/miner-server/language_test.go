package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/storage"
)

var hanPattern = regexp.MustCompile(`\p{Han}`)

// restoreLanguage 在用例结束时还原进程语言，Setenv 会拒绝并行用例，避免影响同时运行的其他用例
func restoreLanguage(t *testing.T) {
	t.Helper()
	t.Setenv("LC_ALL", "zh_CN.UTF-8")
	t.Cleanup(func() { i18n.Select("zh-CN") })
}

func runCLI(t *testing.T, args []string) int {
	t.Helper()
	restoreLanguage(t)
	return run(args)
}

// newOfflineLayout 用目录占住 Cookie 文件路径，使启动在联网前失败；settings 为空时不创建配置文件
func newOfflineLayout(t *testing.T, settings string) runtime.Layout {
	t.Helper()
	layout := newLayout(t)
	if err := os.Mkdir(layout.CookiesFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if settings != "" {
		if err := os.WriteFile(layout.SettingsFile, []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return layout
}

func captureStderr(t *testing.T, action func()) string {
	t.Helper()
	return captureOutput(t, &os.Stderr, action)
}

func captureOutput(t *testing.T, stream **os.File, action func()) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}
	previous := *stream
	*stream = file
	defer func() { *stream = previous }()
	action()
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return readText(t, file.Name())
}

func readText(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestEnglishSettingAppliesToLogsStateAndHealthcheck(t *testing.T) {
	layout := newOfflineLayout(t, `{"language":"en"}`)
	if code := runCLI(t, []string{"-runtime-dir", layout.RootDir}); code != 1 {
		t.Fatalf("Cookie 文件无法读取时应启动失败, got=%d", code)
	}

	i18n.Select("zh-CN")
	healthcheck := captureStderr(t, func() {
		if code := run([]string{"-runtime-dir", layout.RootDir, "-healthcheck"}); code != 1 {
			t.Errorf("启动失败后应不健康, got=%d", code)
		}
	})

	// 路径可能含汉字，不属于文案；日志和状态文件中的反斜杠是转义过的
	withoutPath := strings.NewReplacer(layout.RootDir, "", strings.ReplaceAll(layout.RootDir, `\`, `\\`), "")
	for name, output := range map[string]struct{ text, want string }{
		"日志":   {readText(t, layout.LogFile), "failed to initialize the authentication state"},
		"状态文件": {readText(t, layout.StateFile), "failed to initialize the authentication state"},
		"健康检查": {healthcheck, "unhealthy: failed to initialize the authentication state"},
	} {
		if !strings.Contains(output.text, output.want) || hanPattern.MatchString(withoutPath.Replace(output.text)) {
			t.Errorf("%s应为英文且包含 %q:\n%s", name, output.want, output.text)
		}
	}
}

func TestLanguageFollowsSystemByDefault(t *testing.T) {
	restoreLanguage(t)
	i18n.Select(i18n.Auto)
	want := i18n.T("cli.init_auth_state_failed")

	for _, initial := range i18n.Languages() {
		t.Run(initial, func(t *testing.T) {
			layout := newOfflineLayout(t, "")
			i18n.Select(initial)
			if code := runCLI(t, []string{"-runtime-dir", layout.RootDir}); code != 1 {
				t.Fatalf("Cookie 文件无法读取时应启动失败, got=%d", code)
			}
			if logs := readText(t, layout.LogFile); !strings.Contains(logs, want) {
				t.Errorf("日志应使用系统语言，包含 %q:\n%s", want, logs)
			}
		})
	}
}

func TestHealthcheckIgnoresBrokenSettings(t *testing.T) {
	restoreLanguage(t)
	const broken = `{"language":"en",`
	layout := newOfflineLayout(t, broken)
	if err := storage.SaveJSONFile(layout.StateFile, app.RuntimeState{Healthy: true, UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"-runtime-dir", layout.RootDir, "-healthcheck"}); code != 0 {
		t.Errorf("配置写错不应影响健康检查结果, got=%d", code)
	}
	if got := readText(t, layout.SettingsFile); got != broken {
		t.Errorf("健康检查不应改动配置文件: %q", got)
	}
}

func TestAlreadyRunningFollowsLanguageSetting(t *testing.T) {
	layout := newOfflineLayout(t, `{"language":"en"}`)
	lock, err := runtime.AcquireInstanceLock(layout.LockFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	}()

	output := captureStderr(t, func() {
		if code := runCLI(t, []string{"-runtime-dir", layout.RootDir}); code != 3 {
			t.Errorf("已有实例时应返回 3, got=%d", code)
		}
	})
	if output == "" || hanPattern.MatchString(output) {
		t.Errorf("已有实例的提示应为英文: %q", output)
	}
}

func TestSettingsErrorsFollowLanguageSetting(t *testing.T) {
	for name, field := range map[string]string{
		"取值无效": `"proxy":"127.0.0.1:7890"`,
		"类型错误": `"watch_stall_minutes":"ten"`,
	} {
		t.Run(name, func(t *testing.T) {
			layout := newOfflineLayout(t, `{"language":"en",`+field+`}`)
			output := captureStderr(t, func() {
				if code := runCLI(t, []string{"-runtime-dir", layout.RootDir}); code != 4 {
					t.Errorf("配置写错应返回 4, got=%d", code)
				}
			})
			if !strings.Contains(output, "Failed to load settings") {
				t.Errorf("其他字段写错时仍应按 language 显示: %q", output)
			}
		})
	}
}
