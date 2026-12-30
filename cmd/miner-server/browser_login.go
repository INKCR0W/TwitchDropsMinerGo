package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/browserlogin"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/runtime"
)

const maxManualCallbackBytes = 8 * 1024

// errInputInterrupted 表示用户在关闭回显的终端按了 Ctrl+C，此时不会产生信号，ctx 也不会取消
var errInputInterrupted = i18n.Error("cli.input_interrupted")

func isInterrupted(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, errInputInterrupted)
}

func runBrowserLogin(ctx context.Context, layout runtime.Layout, settings config.Settings, logger *slog.Logger, input io.Reader, output io.Writer) int {
	state, client, err := newAuthState(layout, settings, logger)
	if err != nil {
		logger.Error("cli.init_login_client_failed", "error", err)
		return 1
	}
	defer func() {
		if err := client.Close(); err != nil {
			logger.Warn("cli.close_login_client_failed", "error", err)
		}
	}()
	login := browserLogin{state: state, layout: layout, input: input, output: output}
	if err := login.run(ctx); err != nil {
		return failLogin(ctx, logger, err)
	}
	return 0
}

func failLogin(ctx context.Context, logger *slog.Logger, err error) int {
	message := "cli.browser_login_failed"
	if isInterrupted(ctx, err) {
		message = "cli.login_interrupted"
	}
	logger.Error(message, "error", err)
	return 1
}

// browserLogin 引导用户在浏览器登录并保存结果，-login 和终端启动共用
type browserLogin struct {
	state  *auth.State
	layout runtime.Layout
	input  io.Reader
	output io.Writer
}

func (l browserLogin) run(ctx context.Context) error {
	if err := l.checkConnection(ctx); err != nil {
		return err
	}
	token, err := l.authorize(ctx)
	if err != nil {
		return err
	}
	if err := l.save(ctx, token); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(l.output, i18n.T("cli.login_succeeded")); err != nil {
		return i18n.Error("cli.print_login_result_failed")
	}
	return nil
}

// checkConnection 在用户登录之前确认能连上 Twitch，避免登录完才发现结果用不了
func (l browserLogin) checkConnection(ctx context.Context) error {
	if _, err := fmt.Fprintln(l.output, i18n.T("cli.checking_connection")); err != nil {
		return i18n.Error("cli.print_connection_prompt_failed")
	}
	err := l.state.CheckReachable(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return i18n.Error("cli.twitch_unreachable", "settings_file", l.layout.SettingsFile, "error", err)
	}
	return nil
}

func (l browserLogin) authorize(ctx context.Context) (string, error) {
	loginCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	return browserlogin.Login(loginCtx, func(ctx context.Context, address string) (string, error) {
		if _, err := fmt.Fprintln(l.output, i18n.T("cli.authorize_prompt", "address", address)); err != nil {
			return "", i18n.Error("cli.print_authorize_prompt_failed")
		}
		callback, err := readManualCallback(ctx, l.input)
		if _, outputErr := fmt.Fprintln(l.output); outputErr != nil {
			return "", errors.Join(err, i18n.Error("cli.print_input_prompt_failed"))
		}
		return callback, err
	})
}

// save 校验并保存登录，暂时连不上或写不进磁盘时用同一登录重试，不让用户重新登录
func (l browserLogin) save(ctx context.Context, token string) error {
	const (
		retryDelay = 10 * time.Second
		retryLimit = 10 * time.Minute
	)
	deadline := time.Now().Add(retryLimit)
	for {
		err := l.state.Login(ctx, token)
		if !canRetryLogin(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return i18n.Error("cli.login_save_gave_up", "error", err)
		}
		if _, outputErr := fmt.Fprintln(l.output, i18n.T("cli.login_save_retrying", "remaining", remaining.Round(time.Second), "error", err)); outputErr != nil {
			return i18n.Error("cli.print_retry_prompt_failed")
		}
		select {
		case <-time.After(retryDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// canRetryLogin 判断登录没能保存后能否用同一登录重试，不需要用户重新登录
func canRetryLogin(err error) bool {
	return errors.Is(err, auth.ErrValidateUnavailable) || errors.Is(err, auth.ErrLoginNotSaved)
}

func ensureStartupLogin(ctx context.Context, canInteract bool, validate func(context.Context) error, login func(context.Context) error, logger *slog.Logger) error {
	if !canInteract {
		return nil
	}
	validateCtx, cancel := context.WithTimeout(ctx, time.Minute)
	err := validate(validateCtx)
	cancel()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !errors.Is(err, auth.ErrLoginRequired) {
		logger.Warn("cli.startup_auth_deferred", "error", err)
		return nil
	}
	return login(ctx)
}

func readManualCallback(ctx context.Context, input io.Reader) (callback string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	readLine := func() (string, error) {
		line, err := bufio.NewReader(io.LimitReader(input, maxManualCallbackBytes+1)).ReadString('\n')
		if len(line) > maxManualCallbackBytes {
			return "", i18n.Error("cli.callback_too_long")
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return "", i18n.Error("cli.read_callback_failed")
		}
		return strings.TrimSpace(line), nil
	}
	if file, ok := input.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		state, err := term.MakeRaw(int(file.Fd()))
		if err != nil {
			return "", i18n.Error("cli.disable_echo_failed")
		}
		defer func() {
			if err := term.Restore(int(file.Fd()), state); err != nil {
				callback = ""
				resultErr = errors.Join(resultErr, i18n.Error("cli.restore_terminal_failed"))
			}
		}()
		// 先关闭回显，再启动读取，取消时不会被读取协程重新改回终端模式
		readLine = func() (string, error) {
			return readHiddenCallback(input)
		}
	}
	return awaitInput(ctx, readLine)
}

func readHiddenCallback(input io.Reader) (string, error) {
	terminal := term.NewTerminal(struct {
		io.Reader
		io.Writer
	}{input, io.Discard}, "")
	line, err := terminal.ReadPassword("")
	if errors.Is(err, io.EOF) {
		return "", errInputInterrupted
	}
	if err != nil {
		return "", i18n.Error("cli.read_callback_failed")
	}
	return strings.TrimSpace(line), nil
}

func awaitInput(ctx context.Context, read func() (string, error)) (string, error) {
	type result struct {
		value string
		err   error
	}
	// CLI 只接收一次输入，取消后直接退出，不重复创建仍阻塞的读取协程
	completed := make(chan result, 1)
	go func() {
		value, err := read()
		completed <- result{value: value, err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case input := <-completed:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return input.value, input.err
	}
}
