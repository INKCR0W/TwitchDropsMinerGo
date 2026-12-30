package browserlogin

import (
	"context"
	"strings"

	"twitchdropsminergo/internal/i18n"
)

// Login 由调用方展示授权地址并接收完整回调，不访问浏览器配置或日常会话
func Login(ctx context.Context, receive func(context.Context, string) (string, error)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if receive == nil {
		return "", i18n.Error("browserlogin.receiver_required")
	}
	address, state, err := loginURL()
	if err != nil {
		return "", err
	}
	callback, err := receive(ctx, address)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	token, err := callbackToken(strings.TrimSpace(callback), state)
	if err != nil {
		return "", err
	}
	if token == "" {
		return "", i18n.Error("browserlogin.result_not_found")
	}
	return token, nil
}
