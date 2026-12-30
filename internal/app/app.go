package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/storage"
)

type StateStore interface {
	Load() (RuntimeState, error)
	Save(RuntimeState) error
}

type RuntimeState struct {
	RunCount      int             `json:"run_count"`
	Running       bool            `json:"running"`
	Healthy       bool            `json:"healthy"`
	LastError     string          `json:"last_error,omitempty"`
	LastStartedAt time.Time       `json:"last_started_at,omitzero"`
	LastStoppedAt time.Time       `json:"last_stopped_at,omitzero"`
	UpdatedAt     time.Time       `json:"updated_at,omitzero"`
	HeartbeatAt   time.Time       `json:"heartbeat_at,omitzero"`
	Auth          AuthStatus      `json:"auth"`
	Schedule      ScheduleStatus  `json:"schedule"`
	Settings      config.Settings `json:"settings"`
}

type Options struct {
	Logger     *slog.Logger
	StateStore StateStore
	Settings   config.Store
	Now        func() time.Time
}

type App struct {
	logger     *slog.Logger
	stateStore StateStore
	mu         sync.RWMutex
	saveMu     sync.Mutex
	state      RuntimeState
	current    config.Settings
	now        func() time.Time
}

func DefaultRuntimeState() RuntimeState {
	return RuntimeState{
		Settings: config.DefaultSettings().Sanitized(),
	}
}

func New(options Options) (*App, error) {
	if options.Logger == nil {
		options.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	if options.Now == nil {
		options.Now = time.Now
	}

	state := DefaultRuntimeState()
	if options.StateStore != nil {
		loadedState, err := options.StateStore.Load()
		if err != nil {
			if !errors.Is(err, storage.ErrCorrupt) {
				return nil, i18n.Error("app.load_state_failed", "error", err)
			}
			options.Logger.Warn("app.state_file_corrupt", "error", err)
			loadedState = DefaultRuntimeState()
		}
		state = loadedState
	}

	settings := config.DefaultSettings()
	if options.Settings != nil {
		loadedSettings, err := options.Settings.Load()
		if err != nil {
			return nil, i18n.Error("app.load_settings_failed", "error", err)
		}
		settings = loadedSettings.Clone()
	}
	state.Settings = settings.Sanitized()

	return &App{
		logger:     options.Logger,
		stateStore: options.StateStore,
		state:      state,
		current:    settings,
		now:        options.Now,
	}, nil
}

func (a *App) Run(ctx context.Context) error {
	if ctx == nil {
		return i18n.Error("app.context_required")
	}

	if err := a.markStarted(); err != nil {
		a.logger.Warn("app.save_started_failed_continuing", "error", err)
	}

	state := a.RuntimeState()
	a.logger.Info("app.service_started", "run_count", state.RunCount)

	<-ctx.Done()

	if err := ctx.Err(); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	if err := a.markStopped(); err != nil {
		a.logger.Warn("app.save_stopped_failed", "error", err)
	}

	state = a.RuntimeState()
	a.logger.Info("app.service_stopped", "run_count", state.RunCount)
	return nil
}

func (a *App) markStarted() error {
	a.mu.Lock()
	stamp := a.now().UTC()
	a.state.RunCount++
	a.state.Running = true
	a.state.Healthy = true
	a.state.LastError = ""
	a.state.LastStartedAt = stamp
	a.state.UpdatedAt = stamp
	a.state.Settings = a.current.Sanitized()
	a.mu.Unlock()

	return a.saveState("app.save_started_failed")
}

func (a *App) markStopped() error {
	a.mu.Lock()
	stamp := a.now().UTC()
	a.state.Running = false
	a.state.LastStoppedAt = stamp
	a.state.UpdatedAt = stamp
	a.mu.Unlock()

	return a.saveState("app.save_stopped_failed")
}

func (a *App) RuntimeState() RuntimeState {
	if a == nil {
		return DefaultRuntimeState()
	}

	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.state.clone()
}

func (a *App) Settings() config.Settings {
	if a == nil {
		return config.DefaultSettings()
	}

	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.current.Clone()
}

func (a *App) UpdateObservation(observation Observation) error {
	if a == nil {
		return i18n.Error("app.uninitialized")
	}

	normalized := observation.normalized(a.Settings())
	var shouldSave bool

	a.mu.Lock()
	next := a.state.clone()
	next.Healthy = normalized.Healthy
	next.LastError = strings.TrimSpace(normalized.LastError)
	next.HeartbeatAt = normalized.Heartbeat
	next.Auth = normalized.Auth
	next.Schedule = normalized.Schedule
	next.Settings = normalized.Settings
	if !runtimeStateEqual(a.state, next) {
		next.UpdatedAt = a.now().UTC()
		shouldSave = true
	}
	a.state = next
	a.mu.Unlock()

	if !shouldSave {
		return nil
	}
	return a.saveState("app.save_observation_failed")
}

func (a *App) RecordFailure(err error) error {
	if a == nil {
		return i18n.Error("app.uninitialized")
	}
	if err == nil {
		return nil
	}

	a.mu.Lock()
	a.state.Running = false
	a.state.Healthy = false
	a.state.LastError = strings.TrimSpace(err.Error())
	a.state.UpdatedAt = a.now().UTC()
	a.state.Settings = a.current.Sanitized()
	a.mu.Unlock()

	return a.saveState("app.save_failure_failed")
}

func (a *App) saveState(action string) error {
	if a.stateStore == nil {
		return nil
	}
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	// 在取得保存顺序后读取当前状态，避免较早的请求晚到而写回旧快照
	state := a.RuntimeState()
	if err := a.stateStore.Save(state); err != nil {
		return fmt.Errorf("%s: %w", i18n.T(action), err)
	}
	return nil
}
