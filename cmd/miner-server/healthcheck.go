package main

import (
	"fmt"
	"os"
	"time"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/scheduler"
	"twitchdropsminergo/internal/storage"
)

const (
	healthcheckStaleAfter = 5 * time.Minute
	stepFailureLimit      = 5 * time.Minute
	// 有的进展要等定时刷新才看得到
	noProgressLimit = scheduler.DefaultMaintenanceReload + 10*time.Minute
	// 失败的领取最迟在定时刷新时重试
	claimFailureLimit = noProgressLimit
)

// unhealthyReason 返回不健康的原因，健康时为空。文字里写起点而不写时长，否则每次同步都会落盘
func unhealthyReason(login auth.Snapshot, status scheduler.StatusSnapshot, now time.Time) string {
	if login.UserID <= 0 {
		return auth.ErrLoginRequired.Error()
	}

	formatSince := func(since time.Time) string { return since.Local().Format("2006-01-02 15:04 -07:00") }
	// 有进展说明当时没有问题，从最近一次进展重新算起
	stuckFor := func(problemSince time.Time, limit time.Duration) (string, bool) {
		since := problemSince
		if status.LastProgressAt.After(since) {
			since = status.LastProgressAt
		}
		return formatSince(since), !problemSince.IsZero() && now.Sub(since) >= limit
	}
	if since, stuck := stuckFor(status.ErrorSince, stepFailureLimit); stuck {
		return i18n.T("cli.unhealthy_step_failing", "since", since, "error", status.LastError)
	}
	if since, stuck := stuckFor(status.WatchingSince, noProgressLimit); stuck {
		return i18n.T("cli.unhealthy_no_progress", "since", since)
	}
	// 别的掉宝有进展不代表这个能领到
	if failure := status.ClaimFailure; !failure.Since.IsZero() && now.Sub(failure.Since) >= claimFailureLimit {
		return i18n.T("cli.unhealthy_claim_failing",
			"campaign", failure.Campaign,
			"drop", failure.Drop,
			"since", formatSince(failure.Since),
			"reason", failure.Reason,
		)
	}
	return ""
}

func runHealthcheck(runtimeDir string) int {
	layout, err := runtime.ResolveLayout(runtimeDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("cli.resolve_runtime_dir_failed", "error", err))
		return 1
	}
	selectConfiguredLanguage(layout.SettingsFile)

	state, err := storage.LoadJSONFile(layout.StateFile, app.RuntimeState{})
	if err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("cli.read_state_file_failed", "error", err))
		return 1
	}

	if err := healthcheckState(state, time.Now().UTC()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func healthcheckState(state app.RuntimeState, now time.Time) error {
	if now.Sub(state.UpdatedAt) > healthcheckStaleAfter {
		return i18n.Error("cli.heartbeat_stopped", "updated_at", state.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if state.Healthy {
		return nil
	}
	return i18n.Error("cli.unhealthy", "reason", state.LastError)
}
