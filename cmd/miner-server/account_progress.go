package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/progress"
	"twitchdropsminergo/internal/rewards"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/scheduler"
)

type accountProgressStores struct {
	rewards *rewards.FileStore
	watch   *progress.FileStore
}

// waitForAuthentication 重试到认证通过，只有需要重新登录或 ctx 结束时返回错误
func waitForAuthentication(ctx context.Context, validate func(context.Context) error, application *app.App, logger *slog.Logger) error {
	const retryDelay = scheduler.DefaultErrorRetryDelay
	for {
		err := validate(ctx)
		if err == nil || errors.Is(err, auth.ErrLoginRequired) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		logger.Warn("启动认证校验失败，等待后重试", "error", err, "retry_delay", retryDelay.String())
		if recordErr := application.RecordFailure(err); recordErr != nil {
			logger.Warn("写入失败状态失败", "error", recordErr)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryDelay):
		}
	}
}

func initializeAccountProgress(ctx context.Context, layout runtime.Layout, state *portableAuthState) (accountProgressStores, error) {
	userID, err := state.BindUser(ctx)
	if err != nil {
		return accountProgressStores{}, err
	}
	files, err := layout.ProgressFilesForUser(userID)
	if err != nil {
		return accountProgressStores{}, err
	}
	reward, err := rewards.NewFileStore(files.RewardsFile)
	if err != nil {
		return accountProgressStores{}, err
	}
	watch, err := progress.NewFileStore(files.ProgressFile)
	if err != nil {
		return accountProgressStores{}, err
	}
	return accountProgressStores{rewards: reward, watch: watch}, nil
}
