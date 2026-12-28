package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/runtime"
)

func runSessionImport(ctx context.Context, layout runtime.Layout, settings config.Settings, logger *slog.Logger, path string, stdin io.Reader, stdout io.Writer) int {
	fail := func(message string, err error) int {
		if ctx.Err() != nil {
			message = "会话导入已中断"
		}
		logger.Error(message, "error", err)
		return 1
	}
	read := func() (sessionFile, error) {
		session, err := auth.ReadSession(stdin)
		return sessionFile{Session: session}, err
	}
	if path != "-" {
		lockCtx, cancelLock := context.WithTimeout(ctx, time.Minute)
		defer cancelLock()
		lock, err := runtime.AcquireSessionLock(lockCtx, path)
		if err != nil {
			return fail("获取会话文件锁失败", err)
		}
		defer func() {
			if err := lock.Close(); err != nil {
				logger.Warn("释放会话文件锁失败", "error", err)
			}
		}()
		read = func() (sessionFile, error) { return readSessionFile(path) }
	}
	file, err := awaitInput(ctx, read)
	if err != nil {
		return fail("读取会话失败", err)
	}
	state, client, err := newSessionAuthState(layout, settings, logger)
	if err != nil {
		return fail("初始化会话导入认证失败", err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			logger.Warn("关闭会话导入客户端失败", "error", err)
		}
	}()
	validateCtx, cancelValidate := context.WithTimeout(ctx, time.Minute)
	defer cancelValidate()
	if err := state.ImportSession(validateCtx, file.Session); err != nil {
		return fail("导入会话失败", err)
	}
	settleDefaultSession(logger, layout.SessionFile, file.info)
	if _, err := fmt.Fprintf(stdout, "Android 会话已导入，user_id=%d\n", state.Snapshot().UserID); err != nil {
		return fail("输出会话导入结果失败", err)
	}
	return 0
}

func newSessionAuthState(layout runtime.Layout, settings config.Settings, logger *slog.Logger) (*auth.State, *httpclient.Client, error) {
	client, err := httpclient.New(httpclient.Options{
		Logger: logger, Settings: settings, CookiesPath: layout.CookiesFile,
		ClientInfo: httpclient.AndroidAppClient,
	})
	if err != nil {
		return nil, nil, err
	}
	state, err := auth.New(auth.Options{HTTPClient: client, ClientInfo: httpclient.AndroidAppClient})
	if err != nil {
		return nil, nil, errors.Join(err, client.Close())
	}
	return state, client, nil
}
