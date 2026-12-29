package httpclient

import (
	"net/http"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"twitchdropsminergo/internal/storage"
)

func TestPersistentJarConcurrentAccessAndSave(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cookies.json")
	jar, err := NewPersistentJar(path, nil)
	if err != nil {
		t.Fatalf("NewPersistentJar 返回错误: %v", err)
	}

	targetURL, err := url.Parse("https://www.twitch.tv/")
	if err != nil {
		t.Fatalf("解析 URL 失败: %v", err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				jar.SetCookies(targetURL, []*http.Cookie{{
					Name: "auth-token", Value: "v", Path: "/", Domain: "www.twitch.tv",
				}})
				_ = jar.Cookies(targetURL)
			}
		}()
	}

	for range 20 {
		_ = jar.Save()
	}
	close(stop)
	wg.Wait()
}

func TestPersistentJarRoundTrip(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cookies.json")
	jar, err := NewPersistentJar(path, nil)
	if err != nil {
		t.Fatalf("NewPersistentJar 返回错误: %v", err)
	}

	targetURL, err := url.Parse("https://www.twitch.tv/settings/profile")
	if err != nil {
		t.Fatalf("解析 URL 失败: %v", err)
	}

	jar.SetCookies(targetURL, []*http.Cookie{
		{
			Name:     "auth-token",
			Value:    "secret",
			Path:     "/",
			Domain:   "www.twitch.tv",
			Expires:  time.Now().Add(time.Hour).UTC(),
			HttpOnly: true,
			Secure:   true,
		},
	})
	if err := jar.Save(); err != nil {
		t.Fatalf("Save 返回错误: %v", err)
	}

	reloadedJar, err := NewPersistentJar(path, nil)
	if err != nil {
		t.Fatalf("重新创建 Cookie Jar 返回错误: %v", err)
	}

	cookies := reloadedJar.Cookies(targetURL)
	if len(cookies) != 1 {
		t.Fatalf("期望恢复 1 个 cookie，实际为 %d", len(cookies))
	}
	if cookies[0].Name != "auth-token" || cookies[0].Value != "secret" {
		t.Fatalf("恢复的 cookie 不匹配: %#v", cookies[0])
	}
}

func TestPersistentJarDropsExpiredCookies(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cookies.json")
	jar, err := NewPersistentJar(path, nil)
	if err != nil {
		t.Fatalf("NewPersistentJar 返回错误: %v", err)
	}

	targetURL, err := url.Parse("https://id.twitch.tv/oauth2")
	if err != nil {
		t.Fatalf("解析 URL 失败: %v", err)
	}

	jar.SetCookies(targetURL, []*http.Cookie{
		{
			Name:    "expired",
			Value:   "gone",
			Domain:  "id.twitch.tv",
			Path:    "/",
			Expires: time.Now().Add(-time.Minute).UTC(),
		},
	})

	if err := jar.Save(); err != nil {
		t.Fatalf("Save 返回错误: %v", err)
	}

	reloadedJar, err := NewPersistentJar(path, nil)
	if err != nil {
		t.Fatalf("重新创建 Cookie Jar 返回错误: %v", err)
	}

	if cookies := reloadedJar.Cookies(targetURL); len(cookies) != 0 {
		t.Fatalf("过期 cookie 不应被恢复: %#v", cookies)
	}
}

func TestLoadingExpiredCookieKeepsValidOneWithSameName(t *testing.T) {
	t.Parallel()
	now := time.Now()
	shared := func(value string, expires time.Time) []persistedCookie {
		return []persistedCookie{{Name: "unique_id", Value: value, Path: "/", Domain: "twitch.tv", Expires: expires}}
	}
	path := filepath.Join(t.TempDir(), "cookies.json")
	if err := storage.SaveJSONFile(path, persistedJar{Cookies: map[string][]persistedCookie{
		"https://www.twitch.tv/": shared("valid", now.Add(time.Hour)),
		"https://gql.twitch.tv/": shared("expired", now.Add(-time.Hour)),
	}}); err != nil {
		t.Fatal(err)
	}

	// 读取顺序不固定，多读几次才能都覆盖到
	for range 50 {
		jar, err := NewPersistentJar(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		cookies := jar.Cookies(&url.URL{Scheme: "https", Host: "www.twitch.tv", Path: "/"})
		if len(cookies) != 1 || cookies[0].Value != "valid" {
			t.Fatalf("有效的 Cookie 应保留: %v", cookies)
		}
	}
}
