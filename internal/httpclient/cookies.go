package httpclient

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sync"
	"time"

	"twitchdropsminergo/internal/i18n"
)

type cookieKey struct {
	Name   string
	Domain string
	Path   string
}

type persistedJar struct {
	Cookies map[string][]persistedCookie `json:"cookies"`
}

type persistedCookie struct {
	Name     string    `json:"name"`
	Value    string    `json:"value"`
	Path     string    `json:"path,omitempty"`
	Domain   string    `json:"domain,omitempty"`
	Expires  time.Time `json:"expires,omitzero"`
	MaxAge   int       `json:"max_age,omitempty"`
	Secure   bool      `json:"secure,omitempty"`
	HTTPOnly bool      `json:"http_only,omitempty"`
	SameSite int       `json:"same_site,omitempty"`
}

type PersistentJar struct {
	path   string
	jar    *cookiejar.Jar
	logger *slog.Logger
	mu     sync.Mutex
	saveMu sync.Mutex
	stored map[string]map[cookieKey]persistedCookie
}

func NewPersistentJar(path string, logger *slog.Logger) (*PersistentJar, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, i18n.Error("httpclient.create_cookie_jar_failed", "error", err)
	}

	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	persistentJar := &PersistentJar{
		path:   path,
		jar:    jar,
		logger: logger,
		stored: make(map[string]map[cookieKey]persistedCookie),
	}

	if err := persistentJar.load(); err != nil {
		return nil, err
	}

	return persistentJar, nil
}

func (j *PersistentJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil {
		return
	}

	j.mu.Lock()
	defer j.mu.Unlock()

	j.jar.SetCookies(u, cookies)
	if u == nil {
		return
	}

	key := canonicalCookieURL(u)

	perURL := j.stored[key]
	if perURL == nil {
		perURL = make(map[cookieKey]persistedCookie)
		j.stored[key] = perURL
	}

	for _, cookie := range cookies {
		if cookie == nil || cookie.Name == "" {
			continue
		}

		cookieKey := cookieKey{
			Name:   cookie.Name,
			Domain: cookie.Domain,
			Path:   cookie.Path,
		}

		if shouldDeleteCookie(cookie, time.Now().UTC()) {
			delete(perURL, cookieKey)
			continue
		}

		perURL[cookieKey] = persistedCookie{
			Name:     cookie.Name,
			Value:    cookie.Value,
			Path:     cookie.Path,
			Domain:   cookie.Domain,
			Expires:  cookie.Expires,
			MaxAge:   cookie.MaxAge,
			Secure:   cookie.Secure,
			HTTPOnly: cookie.HttpOnly,
			SameSite: int(cookie.SameSite),
		}
	}

	if len(perURL) == 0 {
		delete(j.stored, key)
	}
}

func (j *PersistentJar) Cookies(u *url.URL) []*http.Cookie {
	if j == nil {
		return nil
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	return j.jar.Cookies(u)
}

func canonicalCookieURL(u *url.URL) string {
	if u == nil {
		return ""
	}

	normalized := &url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.EscapedPath(),
	}
	if normalized.Path == "" {
		normalized.Path = "/"
	}

	return normalized.String()
}

func shouldDeleteCookie(cookie *http.Cookie, now time.Time) bool {
	if cookie == nil {
		return true
	}
	if cookie.MaxAge < 0 {
		return true
	}
	if !cookie.Expires.IsZero() && !cookie.Expires.After(now) {
		return true
	}
	return false
}
