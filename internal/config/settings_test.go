package config

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"twitchdropsminergo/internal/storage"
)

func TestSmartPrioritySafetyMinutesDefaultAndValidation(t *testing.T) {
	t.Parallel()

	if got := DefaultSettings().SmartPrioritySafetyMinutes; got != DefaultSmartPrioritySafetyMinutes {
		t.Fatalf("默认 smart_priority_safety_minutes 应为 %d, 实际 %d", DefaultSmartPrioritySafetyMinutes, got)
	}

	zero := DefaultSettings()
	zero.SmartPrioritySafetyMinutes = 0
	if err := zero.Validate(); err != nil {
		t.Fatalf("Validate 返回错误: %v", err)
	}
	if zero.SmartPrioritySafetyMinutes != DefaultSmartPrioritySafetyMinutes {
		t.Fatalf("0 应回退为默认 %d, 实际 %d", DefaultSmartPrioritySafetyMinutes, zero.SmartPrioritySafetyMinutes)
	}

	negative := DefaultSettings()
	negative.SmartPrioritySafetyMinutes = -1
	if err := negative.Validate(); err == nil {
		t.Fatal("smart_priority_safety_minutes 为负值应返回错误")
	}

	custom := DefaultSettings()
	custom.SmartPrioritySafetyMinutes = 45
	if err := custom.Validate(); err != nil {
		t.Fatalf("Validate 返回错误: %v", err)
	}
	if custom.SmartPrioritySafetyMinutes != 45 {
		t.Fatalf("自定义值应保留为 45, 实际 %d", custom.SmartPrioritySafetyMinutes)
	}
}

func TestLoadAppliesFileOverridesAndDefaults(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	input := map[string]any{
		"connection_quality": 3,
		"priority":           []string{"A", "A", "B", ""},
		"exclude":            []string{"X", "X", "  "},
		"log": map[string]any{
			"level":        "debug",
			"format":       "json",
			"file_enabled": false,
		},
	}

	if err := storage.SaveJSONFile(path, input); err != nil {
		t.Fatalf("写入测试配置失败: %v", err)
	}

	settings, err := Load(path)
	if err != nil {
		t.Fatalf("Load 返回错误: %v", err)
	}

	if settings.ConnectionQuality != 3 {
		t.Fatalf("ConnectionQuality 不匹配: %d", settings.ConnectionQuality)
	}

	if len(settings.Priority) != 2 || settings.Priority[0] != "A" || settings.Priority[1] != "B" {
		t.Fatalf("Priority 未按预期去重: %#v", settings.Priority)
	}

	if len(settings.Exclude) != 1 || settings.Exclude[0] != "X" {
		t.Fatalf("Exclude 未按预期去重: %#v", settings.Exclude)
	}

	if settings.PriorityMode != PriorityOnly {
		t.Fatalf("PriorityMode 默认值错误: %q", settings.PriorityMode)
	}

	if settings.Log.Level != "debug" || settings.Log.Format != "json" || settings.Log.FileEnabled {
		t.Fatalf("Log 配置不匹配: %#v", settings.Log)
	}
}

func TestLoadRejectsInvalidConnectionQuality(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	if err := storage.SaveJSONFile(path, map[string]any{
		"connection_quality": 0,
	}); err != nil {
		t.Fatalf("写入测试配置失败: %v", err)
	}

	if _, err := Load(path); err == nil {
		t.Fatal("期望非法 connection_quality 返回错误")
	}
}

func TestLoadAcceptsSmartBalancePriorityMode(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	if err := storage.SaveJSONFile(path, map[string]any{
		"priority_mode": "smart_balance",
	}); err != nil {
		t.Fatalf("写入测试配置失败: %v", err)
	}

	settings, err := Load(path)
	if err != nil {
		t.Fatalf("Load 返回错误: %v", err)
	}
	if settings.PriorityMode != SmartBalance {
		t.Fatalf("PriorityMode 应为 smart_balance: %q", settings.PriorityMode)
	}
}

func TestDefaultSettingsConfiguresLogRotation(t *testing.T) {
	t.Parallel()

	settings := DefaultSettings()
	if settings.Log.MaxSizeBytes <= 0 {
		t.Fatalf("默认日志最大大小应启用: %d", settings.Log.MaxSizeBytes)
	}
	if settings.Log.MaxBackups <= 0 {
		t.Fatalf("默认日志备份数量应启用: %d", settings.Log.MaxBackups)
	}
}

func TestSettingsCloneCopiesSlices(t *testing.T) {
	t.Parallel()

	original := Settings{
		Exclude:  []string{"A"},
		Priority: []string{"B"},
	}

	cloned := original.Clone()
	cloned.Exclude[0] = "X"
	cloned.Priority[0] = "Y"

	if original.Exclude[0] != "A" {
		t.Fatalf("Exclude 应保持独立副本: %#v", original.Exclude)
	}
	if original.Priority[0] != "B" {
		t.Fatalf("Priority 应保持独立副本: %#v", original.Priority)
	}
}

func TestSettingsSanitizedRemovesProxyCredentials(t *testing.T) {
	t.Parallel()

	settings := Settings{
		Proxy: "http://user:pass@proxy.example.com:8080",
	}

	sanitized := settings.Sanitized()
	if sanitized.Proxy != "http://proxy.example.com:8080" {
		t.Fatalf("Proxy 脱敏结果错误: %q", sanitized.Proxy)
	}
}

func TestFileStoreLoadsAndSavesSettings(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	store := NewFileStore(path)

	settings := DefaultSettings()
	settings.Priority = []string{"Game A"}

	if err := store.Save(settings); err != nil {
		t.Fatalf("Save 返回错误: %v", err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load 返回错误: %v", err)
	}
	if len(loaded.Priority) != 1 || loaded.Priority[0] != "Game A" {
		t.Fatalf("Load 未返回保存后的配置: %#v", loaded)
	}
}

func TestMainlandDefaultsOffAndIsZero(t *testing.T) {
	t.Parallel()

	if DefaultSettings().Mainland.Enabled {
		t.Fatal("大陆模式默认必须关闭")
	}
	if DefaultSettings().MainlandEnabled() {
		t.Fatal("MainlandEnabled 默认应为 false")
	}

	// 仅设置 Mainland 组时, IsZero 必须为 false, 否则会被整体替换为默认值
	var s Settings
	s.Mainland.Enabled = true
	if s.IsZero() {
		t.Fatal("仅设了 Mainland.Enabled 的配置 IsZero 必须为 false")
	}

	// 全零配置 IsZero 应为 true
	if !(Settings{}).IsZero() {
		t.Fatal("全零配置 IsZero 应为 true")
	}
}

func TestMainlandValidateAllows(t *testing.T) {
	t.Parallel()
	s := DefaultSettings()
	s.Mainland.Enabled = true
	if err := s.Validate(); err != nil {
		t.Fatalf("开启大陆模式不应报错: %v", err)
	}
}

func TestSettingsRejectsUnsupportedProxy(t *testing.T) {
	t.Parallel()
	for _, proxy := range []string{"ftp://proxy.example:8080", "socks4://proxy.example:1080"} {
		t.Run(proxy, func(t *testing.T) {
			settings := DefaultSettings()
			settings.Proxy = proxy
			if err := settings.Validate(); err == nil {
				t.Error("Validate accepted unsupported proxy")
			}
			path := filepath.Join(t.TempDir(), "settings.json")
			if err := Save(path, settings); err == nil {
				t.Error("Save accepted unsupported proxy")
			}
			if err := storage.SaveJSONFile(path, settings); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatal("Load accepted unsupported proxy")
			}
		})
	}
}

func TestParseProxyURLSupportedSchemes(t *testing.T) {
	t.Parallel()
	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			raw := "  " + strings.ToUpper(scheme) + "://proxy-user:proxy-secret@proxy.example:8080/path?query=value#fragment  "
			parsed, err := ParseProxyURL(raw)
			if err != nil {
				t.Fatal(err)
			}
			password, hasPassword := parsed.User.Password()
			if parsed.Scheme != scheme || parsed.Host != "proxy.example:8080" || parsed.User.Username() != "proxy-user" || !hasPassword || password != "proxy-secret" {
				t.Fatal("proxy scheme, host or credentials were not preserved")
			}
			settings := DefaultSettings()
			settings.Proxy = raw
			if err := settings.Validate(); err != nil {
				t.Fatal(err)
			}
			if settings.Proxy != strings.TrimSpace(raw) {
				t.Fatal("Validate did not trim proxy")
			}
		})
	}
	for _, raw := range []string{"", " \t\n"} {
		parsed, err := ParseProxyURL(raw)
		if parsed != nil || err != nil {
			t.Fatalf("empty proxy: %v, %v", parsed, err)
		}
	}
}

func TestProxyErrorsDoNotExposeCredentials(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, raw string }{
		{"unsupported", "ftp://proxy-user:proxy-secret@proxy.example"},
		{"missing_scheme", "//proxy-user:proxy-secret@proxy.example"},
		{"missing_host", "http://proxy-user:proxy-secret@"},
		{"malformed_host", "http://proxy-user:proxy-secret@[invalid"},
		{"malformed_escape", "http://proxy-user:proxy-secret%zz@proxy.example"},
		{"malformed_userinfo", "http://proxy-user:proxy-secret[broken@proxy.example"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := ParseProxyURL(tt.raw)
			if err == nil || parsed != nil {
				t.Fatal("invalid proxy accepted")
			}
			settings := DefaultSettings()
			settings.Proxy = tt.raw
			validationErr := settings.Validate()
			for _, got := range []error{err, validationErr} {
				if got == nil {
					t.Fatal("invalid proxy accepted by Validate")
				}
				if strings.Contains(got.Error(), "proxy-user") || strings.Contains(got.Error(), "proxy-secret") || strings.Contains(got.Error(), tt.raw) {
					t.Fatal("proxy error leaked credentials")
				}
				var urlErr *url.Error
				if errors.As(got, &urlErr) || errors.Unwrap(got) != nil {
					t.Fatal("proxy error retained unsafe parse cause")
				}
			}
			if tt.name == "unsupported" {
				for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
					if !strings.Contains(err.Error(), scheme) {
						t.Fatalf("missing supported scheme %s", scheme)
					}
				}
			}
		})
	}
}
