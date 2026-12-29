package main

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	// 恢复后要等重试的步骤成功，或等到下一次查询进度
	recoveredBy = 3 * time.Minute
	justBefore  = 10 * time.Second
	settledBy   = 5 * time.Second
)

func assertHealthy(t *testing.T, reason string) {
	t.Helper()
	if reason != "" {
		t.Fatalf("应健康，实际: %s", reason)
	}
}

func assertUnhealthy(t *testing.T, reason string, want string) {
	t.Helper()
	if !strings.Contains(reason, want) {
		t.Fatalf("应不健康且原因包含 %q，实际: %q", want, reason)
	}
}

func TestHealthWhilePlaybackKeepsFailing(t *testing.T) {
	t.Parallel()
	for _, stallMinutes := range []int{0, 10} {
		t.Run(fmt.Sprintf("停滞时限%d分钟", stallMinutes), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &miningBackend{playbackFails: true}
				startMining(t, backend, stallMinutes)

				assertHealthy(t, backend.healthAfter(settledBy))
				assertHealthy(t, backend.healthAfter(noProgressLimit-settledBy-justBefore))
				reason := backend.healthAfter(2 * justBefore)
				assertUnhealthy(t, reason, "没有任何进展")
				if later := backend.healthAfter(3 * time.Hour); later != reason {
					t.Fatalf("一直没有恢复时原因不应变化: %q 变成 %q", reason, later)
				}

				backend.change(func() { backend.playbackFails = false })
				assertHealthy(t, backend.healthAfter(recoveredBy))
			})
		})
	}
}

func TestHealthWhileStepKeepsFailing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &miningBackend{}
		service := startMining(t, backend, 10)
		assertHealthy(t, backend.healthAfter(settledBy))

		backend.change(func() { backend.refreshFails = true })
		service.Reload()
		for range 60 {
			assertHealthy(t, backend.healthAfter(time.Minute))
		}
		if service.StatusSnapshot().LastError == "" {
			t.Fatal("前置条件: 刷新应一直失败")
		}

		backend.change(func() { backend.playbackFails = true })
		assertHealthy(t, backend.healthAfter(stepFailureLimit-recoveredBy))
		assertUnhealthy(t, backend.healthAfter(recoveredBy+justBefore), errTwitchDown.Error())

		backend.change(func() { backend.refreshFails = false })
		assertHealthy(t, backend.healthAfter(recoveredBy))
	})
}

func TestHealthWhileIdle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &miningBackend{}
		service := startMining(t, backend, 10)
		assertHealthy(t, backend.healthAfter(time.Hour))

		backend.change(func() { backend.noCampaign = true })
		service.Reload()
		for range 5 * 60 {
			assertHealthy(t, backend.healthAfter(time.Minute))
		}

		backend.change(func() { backend.noCampaign, backend.playbackFails = false, true })
		service.Reload()
		assertHealthy(t, backend.healthAfter(noProgressLimit-justBefore))
		assertUnhealthy(t, backend.healthAfter(2*justBefore), "没有任何进展")
	})
}
