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
	"twitchdropsminergo/internal/storage"
)

type accountProgressStores struct {
	rewards *rewards.FileStore
	watch   *progress.FileStore
}

// progressFlusher 在调度服务退出、不再有新记录后补写进度，与调度服务共用停机时限
type progressFlusher struct {
	service runner
	stores  accountProgressStores
	logger  *slog.Logger
}

func (f progressFlusher) Run(ctx context.Context) error {
	err := f.service.Run(ctx)
	if flushErr := errors.Join(f.stores.rewards.Flush(), f.stores.watch.Flush()); flushErr != nil {
		f.logger.Warn("cli.flush_progress_failed", "error", flushErr)
	}
	return err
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

		logger.Warn("cli.startup_auth_retrying", "error", err, "retry_delay", retryDelay.String())
		if recordErr := application.RecordFailure(err); recordErr != nil {
			logger.Warn("cli.record_failure_failed", "error", recordErr)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryDelay):
		}
	}
}

func initializeAccountProgress(layout runtime.Layout, state *auth.State, logger *slog.Logger) (accountProgressStores, error) {
	files, err := layout.ProgressFilesForUser(state.Snapshot().UserID)
	if err != nil {
		return accountProgressStores{}, err
	}
	reward, err := rewards.NewFileStore(files.RewardsFile)
	if err != nil {
		return accountProgressStores{}, err
	}
	warnQuarantined(logger, reward.Quarantine())
	watch, err := progress.NewFileStore(files.ProgressFile)
	if err != nil {
		return accountProgressStores{}, err
	}
	warnQuarantined(logger, watch.Quarantine())

	logger.Info("cli.account_progress_ready", "rewards_file", files.RewardsFile, "progress_file", files.ProgressFile)
	return accountProgressStores{rewards: reward, watch: watch}, nil
}

func warnQuarantined(logger *slog.Logger, quarantine *storage.Quarantine) {
	if quarantine == nil {
		return
	}
	logger.Warn("cli.progress_file_quarantined",
		"path", quarantine.Path,
		"quarantined", quarantine.Moved,
		"error", quarantine.Cause,
	)
}
