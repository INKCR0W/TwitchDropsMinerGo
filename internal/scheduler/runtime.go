package scheduler

import (
	"io"
	"log/slog"
	"slices"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/pubsub"
)

func New(options Options) (*Scheduler, error) {
	if options.Refresher == nil {
		return nil, i18n.Error("scheduler.refresher_required")
	}
	if options.Tracker == nil {
		return nil, i18n.Error("scheduler.tracker_required")
	}
	if options.PubSub == nil {
		return nil, i18n.Error("scheduler.pubsub_required")
	}
	if options.GQLClient == nil {
		return nil, i18n.Error("scheduler.gql_client_required")
	}
	if options.AuthState == nil {
		return nil, i18n.Error("scheduler.auth_state_required")
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	now := options.Clock
	if now == nil {
		now = time.Now
	}

	sleep := options.Sleep
	if sleep == nil {
		sleep = sleepContext
	}

	watchInterval := options.WatchInterval
	if watchInterval <= 0 {
		watchInterval = DefaultWatchInterval
	}

	progressDelay := options.ProgressDelay
	if progressDelay <= 0 {
		progressDelay = DefaultProgressDelay
	}

	maintenanceReload := options.MaintenanceReload
	if maintenanceReload <= 0 {
		maintenanceReload = DefaultMaintenanceReload
	}

	errorRetryDelay := options.ErrorRetryDelay
	if errorRetryDelay <= 0 {
		errorRetryDelay = DefaultErrorRetryDelay
	}

	directoryLimit := options.DirectoryLimit
	if directoryLimit <= 0 {
		directoryLimit = defaultDirectoryLimit
	}

	maxChannels := options.MaxChannels
	if maxChannels <= 0 {
		maxChannels = pubsub.MaxChannels
	}

	rewardPruneGrace := options.RewardPruneGrace
	if rewardPruneGrace <= 0 {
		rewardPruneGrace = DefaultRewardPruneGrace
	}

	settings := options.Settings.Clone()
	if settings.IsZero() {
		settings = config.DefaultSettings()
	}

	scheduler := &Scheduler{
		logger:            logger,
		settings:          settings,
		refresher:         options.Refresher,
		tracker:           options.Tracker,
		pubsub:            options.PubSub,
		gqlClient:         options.GQLClient,
		authState:         options.AuthState,
		rewardProgress:    options.RewardProgress,
		watchProgress:     options.WatchProgress,
		now:               now,
		sleep:             sleep,
		watchInterval:     watchInterval,
		progressDelay:     progressDelay,
		maintenanceReload: maintenanceReload,
		errorRetryDelay:   errorRetryDelay,
		directoryLimit:    directoryLimit,
		maxChannels:       maxChannels,
		mutationTimeout:   baseMutationTimeout * time.Duration(max(settings.ConnectionQuality, 1)),
		rewardPruneGrace:  rewardPruneGrace,
		state:             StateIdle,
		pending:           make(pendingSteps),
		records:           make(map[int64]channelRecord),
		unclaimedDrops:    make(map[string]unclaimedDrop),
		stepRequested:     make(chan struct{}, 1),
		watchSignal:       make(chan struct{}, 1),
	}

	if registrar, ok := options.Tracker.(channelChangeRegistrar); ok {
		registrar.SetChannelChangeHandler(scheduler.onChannelChange)
	}

	return scheduler, nil
}

func (s *Scheduler) StatusSnapshot() StatusSnapshot {
	if s == nil {
		return StatusSnapshot{}
	}

	s.mu.RLock()
	status := StatusSnapshot{
		State:                  s.state,
		WantedGames:            append([]domain.Game(nil), s.wantedGames...),
		WatchingChannelID:      s.watchingChannelID,
		LastProgressAt:         s.lastProgressAt,
		WatchingSince:          s.watchingSince,
		ClaimFailure:           s.earliestClaimFailureLocked(s.nowUTC()),
		Channels:               s.tracker.Channels(),
		InventoryCampaignCount: len(s.snapshot.Campaigns),
		InventoryDropCount:     len(s.snapshot.Drops),
		UserTopicUserID:        s.userTopicUserID,
	}
	if s.lastRuntimeError != nil {
		status.LastError = s.lastRuntimeError.Error()
		status.ErrorSince = s.runtimeErrorSince
	}
	s.mu.RUnlock()

	if provider, ok := s.pubsub.(pubsubStatusProvider); ok {
		status.PubSub = provider.Status()
	}

	return status
}

func (s *Scheduler) Reload() {
	if s == nil {
		return
	}
	s.requestStep(StateInventoryFetch)
}

func (s *Scheduler) WantedGames() []domain.Game {
	if s == nil {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.wantedGames)
}

func (s *Scheduler) WatchingChannelID() int64 {
	if s == nil {
		return 0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.watchingChannelID
}
