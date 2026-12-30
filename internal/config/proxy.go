package config

import (
	"net/url"
	"strings"

	"twitchdropsminergo/internal/i18n"
)

// ParseProxyURL 解析受支持的代理地址；空地址表示使用默认代理行为
func ParseProxyURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		// url.Parse 的错误可能包含原始 URL 或凭据，不能跨配置边界传播
		return nil, i18n.Error("config.proxy_malformed")
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return nil, i18n.Error("config.proxy_incomplete")
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
		return parsed, nil
	default:
		return nil, i18n.Error("config.proxy_scheme_unsupported")
	}
}
