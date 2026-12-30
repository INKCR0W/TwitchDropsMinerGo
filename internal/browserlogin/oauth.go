package browserlogin

import (
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"strings"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/i18n"
)

func loginURL() (string, string, error) {
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return "", "", i18n.Error("browserlogin.generate_state_failed")
	}
	state := hex.EncodeToString(nonce)
	redirect := url.Values{"client_id": {httpclient.AndroidAppClient.ClientID}, "redirect_uri": {"https://www.twitch.tv/"}, "response_type": {"token"}, "state": {state}}
	query := url.Values{"client_id": {httpclient.AndroidAppClient.ClientID}, "redirect_params": {redirect.Encode()}}
	return "https://www.twitch.tv/login?" + query.Encode(), state, nil
}

func callbackToken(raw, state string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", nil
	}
	// 手机浏览器打开 www.twitch.tv 会被重定向到 m.twitch.tv
	trustedHost := u.Host == "www.twitch.tv" || u.Host == "m.twitch.tv"
	if u.Scheme != "https" || !trustedHost || u.Path != "/" || u.User != nil {
		return "", nil
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", i18n.Error("browserlogin.callback_malformed")
	}
	if query.Get("error") != "" {
		if len(query["state"]) != 1 || query.Get("state") != state {
			return "", i18n.Error("browserlogin.state_mismatch")
		}
		return "", i18n.Error("browserlogin.authorization_denied")
	}
	values, err := url.ParseQuery(u.Fragment)
	if err != nil {
		return "", i18n.Error("browserlogin.callback_malformed")
	}
	if values.Get("access_token") == "" && values.Get("error") == "" {
		return "", nil
	}
	if len(values["state"]) != 1 || values.Get("state") != state {
		return "", i18n.Error("browserlogin.state_mismatch")
	}
	if values.Get("error") != "" {
		return "", i18n.Error("browserlogin.authorization_denied")
	}
	token := values.Get("access_token")
	if len(values["access_token"]) != 1 || token == "" || strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) || !strings.EqualFold(values.Get("token_type"), "bearer") {
		return "", i18n.Error("browserlogin.token_missing")
	}
	return token, nil
}
