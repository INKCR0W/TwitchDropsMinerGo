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
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/runtime"
)

const maxManualCallbackBytes = 8 * 1024

// errInputInterrupted 表示用户在关闭回显的终端按了 Ctrl+C，此时不会产生信号，ctx 也不会取消
var errInputInterrupted = errors.New("用户中断了输入")

func isInterrupted(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, errInputInterrupted)
}

func runBrowserLogin(ctx context.Context, layout runtime.Layout, settings config.Settings, logger *slog.Logger, input io.Reader, output io.Writer) int {
	state, client, err := newSessionAuthState(layout, settings, logger)
	if err != nil {
		logger.Error("初始化登录客户端失败", "error", err)
		return 1
	}
	defer func() {
		if err := client.Close(); err != nil {
			logger.Warn("关闭登录客户端失败", "error", err)
		}
	}()
	login := browserLogin{state: state, layout: layout, logger: logger, input: input, output: output}
	if err := login.run(ctx); err != nil {
		return failLogin(ctx, logger, err)
	}
	return 0
}

func failLogin(ctx context.Context, logger *slog.Logger, err error) int {
	message := "浏览器登录失败"
	if isInterrupted(ctx, err) {
		message = "登录已中断，没有保存"
	}
	logger.Error(message, "error", err)
	return 1
}

// browserLogin 引导用户在浏览器登录并保存结果，-login 和终端启动共用
type browserLogin struct {
	state  *auth.State
	layout runtime.Layout
	logger *slog.Logger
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
	if err := l.save(ctx, auth.Session{
		Version: auth.SessionVersion, ClientID: httpclient.AndroidAppClient.ClientID, AccessToken: token,
	}); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(l.output, "登录成功，Cookie 已保存"); err != nil {
		return errors.New("输出登录结果失败")
	}
	settleDefaultSession(l.logger, l.layout.SessionFile, nil)
	return nil
}

// checkConnection 在用户登录之前确认能连上 Twitch，避免登录完才发现结果用不了
func (l browserLogin) checkConnection(ctx context.Context) error {
	if _, err := fmt.Fprintln(l.output, "正在检查与 Twitch 的连接"); err != nil {
		return errors.New("输出连接提示失败")
	}
	err := l.state.CheckReachable(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("连不上 Twitch，请检查网络；需要代理时确认 %s 的 proxy 字段已正确填写，然后重新运行: %w", l.layout.SettingsFile, err)
	}
	return nil
}

func (l browserLogin) authorize(ctx context.Context) (string, error) {
	loginCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	return browserlogin.Login(loginCtx, func(ctx context.Context, address string) (string, error) {
		if _, err := fmt.Fprintf(l.output, "在平时使用的浏览器中打开下面的地址，完成 Twitch 登录和二步验证：\n%s\n\n登录完成后，复制地址栏的完整地址，粘贴到这里并按回车（输入不会显示）：\n", address); err != nil {
			return "", errors.New("输出授权提示失败")
		}
		callback, err := readManualCallback(ctx, l.input)
		if _, outputErr := fmt.Fprintln(l.output); outputErr != nil {
			return "", errors.Join(err, errors.New("输出授权输入提示失败"))
		}
		return callback, err
	})
}

// save 校验并保存登录结果，暂时连不上或写不进磁盘时用同一登录重试，不让用户重新登录
func (l browserLogin) save(ctx context.Context, session auth.Session) error {
	const (
		retryDelay = 10 * time.Second
		retryLimit = 10 * time.Minute
	)
	deadline := time.Now().Add(retryLimit)
	for {
		err := l.state.ImportSession(ctx, session)
		if !canRetryImport(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("登录一直没能保存，请解决问题后重新登录: %w", err)
		}
		if _, outputErr := fmt.Fprintf(l.output, "登录已完成，但暂时没能保存，还会重试 %s，按 Ctrl+C 可以放弃: %v\n", remaining.Round(time.Second), err); outputErr != nil {
			return errors.New("输出重试提示失败")
		}
		select {
		case <-time.After(retryDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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
		logger.Warn("启动时暂未完成认证校验，将继续重试", "error", err)
		return nil
	}
	var fileErr *sessionFileError
	if errors.As(err, &fileErr) {
		logger.Warn("不能用会话文件登录，需要在浏览器登录", "error", fileErr)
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
			return "", errors.New("授权结果地址过长")
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return "", errors.New("读取授权结果失败")
		}
		return strings.TrimSpace(line), nil
	}
	if file, ok := input.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		state, err := term.MakeRaw(int(file.Fd()))
		if err != nil {
			return "", errors.New("无法关闭终端输入回显")
		}
		defer func() {
			if err := term.Restore(int(file.Fd()), state); err != nil {
				callback = ""
				resultErr = errors.Join(resultErr, errors.New("恢复终端输入模式失败"))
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
		return "", errors.New("读取授权结果失败")
	}
	return strings.TrimSpace(line), nil
}

func awaitInput[T any](ctx context.Context, read func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	var none T
	// CLI 只接收一次输入，取消后直接退出，不重复创建仍阻塞的读取协程
	completed := make(chan result, 1)
	go func() {
		value, err := read()
		completed <- result{value: value, err: err}
	}()
	select {
	case <-ctx.Done():
		return none, ctx.Err()
	case input := <-completed:
		if err := ctx.Err(); err != nil {
			return none, err
		}
		return input.value, input.err
	}
}
