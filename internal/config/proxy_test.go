package config

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"twitchdropsminergo/internal/storage"
)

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
			if _, err := EnsureFile(path, settings); err == nil {
				t.Error("EnsureFile accepted unsupported proxy")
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
				if errors.As(got, &urlErr) || wrapsError(got) {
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

// wrapsError 同时识别包装一个和多个错误的写法，errors.Unwrap 看不到后者
func wrapsError(err error) bool {
	if multiple, ok := err.(interface{ Unwrap() []error }); ok {
		return len(multiple.Unwrap()) > 0
	}
	return errors.Unwrap(err) != nil
}
