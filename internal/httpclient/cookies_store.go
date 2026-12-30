package httpclient

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/secure"
	"twitchdropsminergo/internal/storage"
)

func (j *PersistentJar) load() error {
	if j.path == "" {
		return nil
	}

	fileData, err := storage.LoadJSONFile(j.path, persistedJar{})
	switch {
	case errors.Is(err, storage.ErrCorrupt):
		// 损坏即丢 auth-token，以空 jar 继续，由用户重新登录；
		// 隔离只是尽力保留现场,失败也不能让 24/7 服务退出
		quarantined, quarantineErr := storage.QuarantineCorrupt(j.path)
		if quarantineErr != nil {
			j.logger.Warn(
				"httpclient.quarantine_cookies_failed",
				"path", j.path,
				"quarantined", quarantined,
				"error", quarantineErr,
				"cause", err,
			)
		} else {
			j.logger.Warn(
				"httpclient.cookies_quarantined",
				"path", j.path,
				"quarantined", quarantined,
				"error", err,
			)
		}
	case err != nil:
		return i18n.Error("httpclient.read_cookie_jar_failed", "error", err)
	}

	now := time.Now()
	for rawURL, persisted := range fileData.Cookies {
		parsedURL, err := url.Parse(rawURL)
		if err != nil {
			return i18n.Error("httpclient.parse_cookie_url_failed", "url", strconv.Quote(rawURL), "error", err)
		}

		cookies := make([]*http.Cookie, 0, len(persisted))
		for _, item := range persisted {
			// 过期的放进 jar 会删掉别的地址下发的同名 Cookie
			if cookie := item.httpCookie(); !shouldDeleteCookie(cookie, now) {
				cookies = append(cookies, cookie)
			}
		}
		j.SetCookies(parsedURL, cookies)
	}
	return nil
}

func (j *PersistentJar) Save() error {
	if j == nil || j.path == "" {
		return nil
	}

	j.saveMu.Lock()
	defer j.saveMu.Unlock()

	j.mu.Lock()
	now := time.Now().UTC()
	fileData := persistedJar{
		Cookies: make(map[string][]persistedCookie, len(j.stored)),
	}
	for rawURL, cookiesByKey := range j.stored {
		cookies := make([]persistedCookie, 0, len(cookiesByKey))
		for _, persisted := range cookiesByKey {
			if shouldDeleteCookie(persisted.httpCookie(), now) {
				continue
			}

			cookies = append(cookies, persisted)
		}

		if len(cookies) == 0 {
			continue
		}

		fileData.Cookies[rawURL] = cookies
	}
	j.mu.Unlock()

	if err := storage.SaveJSONFile(j.path, fileData); err != nil {
		return err
	}
	_ = secure.HardenFile(j.path)
	return nil
}

func (c persistedCookie) httpCookie() *http.Cookie {
	return &http.Cookie{
		Name:     c.Name,
		Value:    c.Value,
		Path:     c.Path,
		Domain:   c.Domain,
		Expires:  c.Expires,
		MaxAge:   c.MaxAge,
		Secure:   c.Secure,
		HttpOnly: c.HTTPOnly,
		SameSite: http.SameSite(c.SameSite),
	}
}
