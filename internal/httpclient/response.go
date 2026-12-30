package httpclient

import (
	"encoding/json"
	"net/http"

	"twitchdropsminergo/internal/i18n"
)

type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

func (r Response) DecodeJSON(target any) error {
	if err := json.Unmarshal(r.Body, target); err != nil {
		return i18n.Error("httpclient.decode_response_failed", "error", err)
	}

	return nil
}

func (r Response) Text() string {
	return string(r.Body)
}
