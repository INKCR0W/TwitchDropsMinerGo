package main

import (
	"cmp"
	"fmt"
	"os"
	"time"

	"twitchdropsminergo/internal/app"
	"twitchdropsminergo/internal/auth"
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
		return fmt.Sprintf("从 %s 起没有任何进展，调度步骤一直失败: %s", since, status.LastError)
	}
	if since, stuck := stuckFor(status.WatchingSince, noProgressLimit); stuck {
		return fmt.Sprintf("从 %s 起一直有频道可看，但没有任何进展，具体原因见日志", since)
	}
	// 别的掉宝有进展不代表这个能领到
	if failure := status.ClaimFailure; !failure.Since.IsZero() && now.Sub(failure.Since) >= claimFailureLimit {
		return fmt.Sprintf("活动 %s 的掉宝 %s 从 %s 起一直领取失败: %s", failure.Campaign, failure.Drop, formatSince(failure.Since), failure.Reason)
	}
	return ""
}

func runHealthcheck(runtimeDir string) int {
	layout, err := runtime.ResolveLayout(runtimeDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "解析运行目录失败: %v\n", err)
		return 1
	}

	state, err := storage.LoadJSONFile(layout.StateFile, app.RuntimeState{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取状态文件失败: %v\n", err)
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
		return fmt.Errorf("状态心跳停止: updated_at=%s", state.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if state.Healthy {
		return nil
	}

	// 旧版本留下的状态文件可能没有原因
	return fmt.Errorf("不健康: %s", cmp.Or(state.LastError, "未知原因"))
}
