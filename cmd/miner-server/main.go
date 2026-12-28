package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/term"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/gql"
	"twitchdropsminergo/internal/httpclient"
	"twitchdropsminergo/internal/inventory"
	"twitchdropsminergo/internal/logging"
	"twitchdropsminergo/internal/pubsub"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/scheduler"
	"twitchdropsminergo/internal/storage"
	"twitchdropsminergo/internal/watch"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

type cliOptions struct {
	RuntimeDir    string
	Healthcheck   bool
	Login         bool
	ImportSession string
}

func run(args []string) int {
	options, err := parseArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "参数错误: %v\n", err)
		return 2
	}

	if options.Healthcheck {
		return runHealthcheck(options.RuntimeDir)
	}

	layout, err := runtime.ResolveLayout(options.RuntimeDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "解析运行目录失败: %v\n", err)
		return 2
	}

	if err := layout.Ensure(); err != nil {
		fmt.Fprintf(os.Stderr, "初始化运行目录失败: %v\n", err)
		return 1
	}

	lock, err := runtime.AcquireInstanceLock(layout.LockFile)
	if err != nil {
		if errors.Is(err, runtime.ErrAlreadyRunning) {
			fmt.Fprintln(os.Stderr, "已有实例运行")
			return 3
		}

		fmt.Fprintf(os.Stderr, "获取单实例锁失败: %v\n", err)
		return 1
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "释放单实例锁失败: %v\n", closeErr)
		}
	}()

	settingsStore := config.NewFileStore(layout.SettingsFile)
	settings, err := settingsStore.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n", err)
		return 4
	}

	logger, closeLogger, err := logging.New(settings.Log, layout.LogFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化日志失败: %v\n", err)
		return 1
	}
	defer func() {
		if closeErr := closeLogger(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "关闭日志文件失败: %v\n", closeErr)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if options.Login {
		return runBrowserLogin(ctx, layout, settings, logger, os.Stdin, os.Stdout)
	}
	if options.ImportSession != "" {
		return runSessionImport(ctx, layout, settings, logger, options.ImportSession, os.Stdin, os.Stdout)
	}

	switch outcome, err := config.EnsureFile(layout.SettingsFile, settings); {
	case err != nil:
		logger.Warn("更新配置文件失败,沿用内存配置继续", "error", err)
	case outcome == config.EnsureCreated:
		logger.Info("已创建配置文件")
	case outcome == config.EnsureUpdated:
		logger.Info("配置文件已更新为当前版本的格式")
	}

	clearPendingLogin(logger, layout.PendingLoginFile)()

	stateStore := storage.NewJSONFile(layout.StateFile, app.DefaultRuntimeState())
	application, err := app.New(app.Options{
		Logger:     logger,
		StateStore: stateStore,
		Settings:   settingsStore,
	})
	if err != nil {
		logger.Error("初始化应用失败", "error", err)
		return 1
	}

	clientInfo := httpclient.AndroidAppClient
	httpClient, err := httpclient.New(httpclient.Options{
		Logger:      logger,
		Settings:    application.Settings(),
		CookiesPath: layout.CookiesFile,
		ClientInfo:  clientInfo,
	})
	if err != nil {
		return failRun(application, logger, "初始化 HTTP 客户端失败", err)
	}
	defer func() {
		if closeErr := httpClient.Close(); closeErr != nil {
			logger.Warn("关闭 HTTP 客户端失败", "error", closeErr)
		}
	}()

	baseAuthState, err := auth.New(auth.Options{
		Logger:               logger,
		HTTPClient:           httpClient,
		ClientInfo:           clientInfo,
		DeviceCodeHandler:    deviceCodeNotifier(logger, os.Stdout, layout.PendingLoginFile),
		AuthenticatedHandler: clearPendingLogin(logger, layout.PendingLoginFile),
	})
	if err != nil {
		return failRun(application, logger, "初始化认证状态失败", err)
	}
	authState := &portableAuthState{State: baseAuthState, sessionFile: layout.SessionFile, logger: logger}
	if err := ensureStartupLogin(ctx, term.IsTerminal(int(os.Stdin.Fd())), authState.Validate, func(ctx context.Context) error {
		return interactiveLogin(ctx, os.Stdin, os.Stdout, baseAuthState)
	}, logger); err != nil {
		return failStartup(ctx, application, logger, "启动前登录失败", err)
	}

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
		return failRun(application, logger, "初始化 GQL 客户端失败", err)
	}

	if err := waitForAuthentication(ctx, authState.Validate, application, logger); err != nil {
		return failStartup(ctx, application, logger, "启动认证失败", err)
	}
	accountProgress, err := initializeAccountProgress(ctx, layout, authState)
	if err != nil {
		return failStartup(ctx, application, logger, "初始化账号进度存储失败", err)
	}
	rewardProgress, watchProgress := accountProgress.rewards, accountProgress.watch

	refresher, err := inventory.NewRefresher(inventory.Options{
		GQLClient:      gqlClient,
		AuthState:      authState,
		RewardProgress: rewardProgress.Snapshot(),
		Logger:         logger,
	})
	if err != nil {
		return failRun(application, logger, "初始化 inventory 刷新器失败", err)
	}

	tracker, err := watch.NewTracker(watch.Options{
		GQLClient:  gqlClient,
		HTTPClient: httpClient,
		AuthState:  authState,
		Logger:     logger,
	})
	if err != nil {
		return failRun(application, logger, "初始化 watch 跟踪器失败", err)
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
		return failRun(application, logger, "初始化 PubSub 管理器失败", err)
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
		return failRun(application, logger, "初始化调度器失败", err)
	}
	stateSync := newLocalStateSync(application, authState, schedulerInstance)

	logger.Info("运行时基础设施已就绪",
		"runtime_dir", layout.RootDir,
		"settings_file", layout.SettingsFile,
		"state_file", layout.StateFile,
		"cookies_file", layout.CookiesFile,
		"rewards_file", layout.RewardsFile,
		"log_file", layout.LogFile,
		"state_observer", "enabled",
	)

	if err := runService(ctx, stop,
		namedRunner{name: "应用状态持久化", runner: application},
		namedRunner{name: "调度服务", runner: schedulerInstance},
		namedRunner{name: "本地状态同步", runner: stateSync},
	); err != nil {
		return failRun(application, logger, "运行时退出失败", err)
	}

	return 0
}

func parseArgs(args []string) (cliOptions, error) {
	var options cliOptions

	flagSet := flag.NewFlagSet("miner-server", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard)
	flagSet.StringVar(&options.RuntimeDir, "runtime-dir", runtime.DefaultRootDir, "运行目录")
	flagSet.BoolVar(&options.Login, "login", false, "在浏览器完成登录并保存 Cookie 后退出")
	flagSet.BoolVar(&options.Healthcheck, "healthcheck", false, "健康检查模式")
	flagSet.StringVar(&options.ImportSession, "import-session", "", "导入 Android 浏览器会话后退出，- 表示标准输入")

	if err := flagSet.Parse(args); err != nil {
		return cliOptions{}, err
	}

	if flagSet.NArg() > 0 {
		return cliOptions{}, fmt.Errorf("不支持的位置参数: %s", strings.Join(flagSet.Args(), " "))
	}
	if options.Healthcheck && (options.ImportSession != "" || options.Login) || options.Login && options.ImportSession != "" {
		return cliOptions{}, fmt.Errorf("healthcheck、login 与 import-session 不能同时使用")
	}

	return options, nil
}

// failStartup 在启动等待期间区分正常停止与失败
func failStartup(ctx context.Context, application *app.App, logger *slog.Logger, message string, err error) int {
	if ctx.Err() != nil {
		logger.Info("启动期间收到停止信号，服务停止")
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
		recordErr := application.RecordFailure(fmt.Errorf("%s: %w", message, err))
		if recordErr != nil && logger != nil {
			logger.Warn("写入失败状态失败", "error", recordErr)
		}
	}
	return 1
}
