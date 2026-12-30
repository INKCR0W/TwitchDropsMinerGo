package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/inventory"
	"twitchdropsminergo/internal/logging"
	"twitchdropsminergo/internal/pubsub"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/scheduler"
	"twitchdropsminergo/internal/storage"
	"twitchdropsminergo/internal/watch"
)

func main() {
	i18n.Select(i18n.Auto)
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	options, err := parseArgs(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Print(usageText())
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("cli.invalid_arguments", "error", err))
		return 2
	}

	if options.Healthcheck {
		return runHealthcheck(options.RuntimeDir)
	}

	layout, err := runtime.ResolveLayout(options.RuntimeDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("cli.resolve_runtime_dir_failed", "error", err))
		return 2
	}

	selectConfiguredLanguage(layout.SettingsFile)
	if err := layout.Ensure(); err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("cli.init_runtime_dir_failed", "error", err))
		return 1
	}

	lock, err := runtime.AcquireInstanceLock(layout.LockFile)
	if err != nil {
		if errors.Is(err, runtime.ErrAlreadyRunning) {
			fmt.Fprintln(os.Stderr, i18n.T("cli.already_running"))
			return 3
		}

		fmt.Fprintln(os.Stderr, i18n.T("cli.acquire_instance_lock_failed", "error", err))
		return 1
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil {
			fmt.Fprintln(os.Stderr, i18n.T("cli.release_instance_lock_failed", "error", closeErr))
		}
	}()

	settingsStore := config.NewFileStore(layout.SettingsFile)
	settings, err := settingsStore.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("cli.load_settings_failed", "error", err))
		return 4
	}

	logger, closeLogger, err := logging.New(settings.Log, layout.LogFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("cli.init_logging_failed", "error", err))
		return 1
	}
	defer func() {
		if closeErr := closeLogger(); closeErr != nil {
			fmt.Fprintln(os.Stderr, i18n.T("cli.close_log_file_failed", "error", closeErr))
		}
	}()
	defer useDefaultLogger(logger)()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	syncSettingsFile(logger, layout.SettingsFile, settings)
	if options.Login {
		return runBrowserLogin(ctx, layout, settings, logger, os.Stdin, os.Stdout)
	}

	stateStore := storage.NewJSONFile(layout.StateFile, app.DefaultRuntimeState())
	application, err := app.New(app.Options{
		Logger:     logger,
		StateStore: stateStore,
		Settings:   settingsStore,
	})
	if err != nil {
		logger.Error("cli.init_app_failed", "error", err)
		return 1
	}

	authState, httpClient, err := newAuthState(layout, application.Settings(), logger)
	if err != nil {
		return failRun(application, logger, "cli.init_auth_state_failed", err)
	}
	defer func() {
		if closeErr := httpClient.Close(); closeErr != nil {
			logger.Warn("cli.close_http_client_failed", "error", closeErr)
		}
	}()

	login := browserLogin{state: authState, layout: layout, input: os.Stdin, output: os.Stdout}
	if err := ensureStartupLogin(ctx, term.IsTerminal(int(os.Stdin.Fd())), authState.Validate, login.run, logger); err != nil {
		return failStartup(ctx, application, logger, "cli.startup_login_failed", err)
	}

	clientInfo := httpclient.AndroidAppClient
	gqlClient, err := gql.NewClient(gql.ClientOptions{
		HTTPClient: httpClient,
		ClientInfo: clientInfo,
		Logger:     logger,
		HeadersProvider: authState.HeadersProvider(auth.HeadersOptions{
			UserAgent: clientInfo.UserAgent,
			GQL:       true,
		}),
		OnUnauthorized: authState.Invalidate,
	})
	if err != nil {
		return failRun(application, logger, "cli.init_gql_client_failed", err)
	}

	if err := waitForAuthentication(ctx, authState.Validate, application, logger); err != nil {
		return failStartup(ctx, application, logger, "cli.startup_auth_failed", err)
	}
	accountProgress, err := initializeAccountProgress(layout, authState, logger)
	if err != nil {
		return failRun(application, logger, "cli.init_account_progress_failed", err)
	}
	rewardProgress, watchProgress := accountProgress.rewards, accountProgress.watch

	refresher, err := inventory.NewRefresher(inventory.Options{
		GQLClient:      gqlClient,
		AuthState:      authState,
		RewardProgress: rewardProgress.Snapshot(),
		Logger:         logger,
	})
	if err != nil {
		return failRun(application, logger, "cli.init_inventory_refresher_failed", err)
	}

	tracker, err := watch.NewTracker(watch.Options{
		GQLClient:  gqlClient,
		HTTPClient: httpClient,
		AuthState:  authState,
		Logger:     logger,
	})
	if err != nil {
		return failRun(application, logger, "cli.init_watch_tracker_failed", err)
	}

	pubsubManager, err := pubsub.NewManager(pubsub.Options{
		Logger: logger,
		Auth:   authState,
		HeadersProvider: authState.HeadersProvider(auth.HeadersOptions{
			UserAgent: clientInfo.UserAgent,
		}),
		ProxyURL: application.Settings().Proxy,
	})
	if err != nil {
		return failRun(application, logger, "cli.init_pubsub_manager_failed", err)
	}

	schedulerInstance, err := scheduler.New(scheduler.Options{
		Logger:         logger,
		Settings:       application.Settings(),
		Refresher:      refresher,
		Tracker:        tracker,
		PubSub:         pubsubManager,
		GQLClient:      gqlClient,
		AuthState:      authState,
		RewardProgress: rewardProgress,
		WatchProgress:  watchProgress,
	})
	if err != nil {
		return failRun(application, logger, "cli.init_scheduler_failed", err)
	}
	stateSync := newLocalStateSync(application, authState, schedulerInstance)

	logger.Info("cli.infrastructure_ready",
		"runtime_dir", layout.RootDir,
		"settings_file", layout.SettingsFile,
		"state_file", layout.StateFile,
		"cookies_file", layout.CookiesFile,
		"log_file", layout.LogFile,
		"state_observer", "enabled",
	)

	if err := runService(ctx, stop,
		namedRunner{name: "cli.component_app_state", runner: application},
		namedRunner{name: "cli.component_scheduler", runner: progressFlusher{service: schedulerInstance, stores: accountProgress, logger: logger}},
		namedRunner{name: "cli.component_state_sync", runner: stateSync},
	); err != nil {
		return failRun(application, logger, "cli.runtime_exited_with_error", err)
	}

	return 0
}

func newAuthState(layout runtime.Layout, settings config.Settings, logger *slog.Logger) (*auth.State, *httpclient.Client, error) {
	client, err := httpclient.New(httpclient.Options{
		Logger:      logger,
		Settings:    settings,
		CookiesPath: layout.CookiesFile,
		ClientInfo:  httpclient.AndroidAppClient,
	})
	if err != nil {
		return nil, nil, err
	}
	state, err := auth.New(auth.Options{Logger: logger, HTTPClient: client, ClientInfo: httpclient.AndroidAppClient})
	if err != nil {
		return nil, nil, errors.Join(err, client.Close())
	}
	return state, client, nil
}

// failStartup 在启动等待期间区分正常停止与失败
func failStartup(ctx context.Context, application *app.App, logger *slog.Logger, message string, err error) int {
	if isInterrupted(ctx, err) {
		logger.Info("cli.stopped_during_startup")
		return 0
	}
	return failRun(application, logger, message, err)
}

func failRun(application *app.App, logger *slog.Logger, message string, err error) int {
	if err == nil {
		return 0
	}
	if logger != nil {
		logger.Error(message, "error", err)
	}
	if application != nil {
		recordErr := application.RecordFailure(fmt.Errorf("%s: %w", i18n.T(message), err))
		if recordErr != nil && logger != nil {
			logger.Warn("cli.record_failure_failed", "error", recordErr)
		}
	}
	return 1
}
