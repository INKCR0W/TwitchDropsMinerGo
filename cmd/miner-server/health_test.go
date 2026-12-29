package main

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/scheduler"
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

func TestHealthWhileFirstRefreshKeepsFailing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &miningBackend{refreshFails: true}
		startMining(t, backend, 10)
		assertHealthy(t, backend.healthAfter(stepFailureLimit-justBefore))
		assertUnhealthy(t, backend.healthAfter(2*justBefore), errTwitchDown.Error())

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

func TestHealthWhileClaimKeepsFailing(t *testing.T) {
	t.Parallel()
	grant := func(b *miningBackend) { b.claimReplies = []claimReply{claimGranted} }
	for name, test := range map[string]struct {
		reply   claimReply
		reason  string
		recover func(*miningBackend)
	}{
		"请求出错，后来领取成功":   {claimFailed, errTwitchDown.Error(), grant},
		"答复拒绝，后来领取成功":   {claimReply{rewards: map[string]any{"status": "INELIGIBLE"}}, "INELIGIBLE", grant},
		"答复无法识别，后来领取成功": {claimReply{}, "拒绝", grant},
		"请求出错，后来在网页领取":  {claimFailed, errTwitchDown.Error(), func(b *miningBackend) { b.claimed = true }},
		"请求出错，后来离开库存":   {claimFailed, errTwitchDown.Error(), func(b *miningBackend) { b.claimReplies = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &miningBackend{claimReplies: []claimReply{test.reply}, claimableTo: time.Now().Add(23 * time.Hour)}
				service := startMining(t, backend, 10)

				assertHealthy(t, backend.healthAfter(settledBy))
				assertHealthy(t, backend.healthAfter(claimFailureLimit-settledBy-justBefore))
				reason := backend.healthAfter(2 * justBefore)
				assertUnhealthy(t, reason, "Facemask")
				assertUnhealthy(t, reason, test.reason)
				if later := backend.healthAfter(3 * time.Hour); later != reason {
					t.Fatalf("一直没有恢复时原因不应变化: %q 变成 %q", reason, later)
				}
				if at := service.StatusSnapshot().LastProgressAt; time.Since(at) > recoveredBy {
					t.Fatalf("前置条件: 别的掉宝应一直有进展，最近一次为 %s", at)
				}

				backend.change(func() { test.recover(backend) })
				assertHealthy(t, backend.healthAfter(scheduler.DefaultMaintenanceReload+settledBy))
			})
		})
	}
}

func TestHealthRecoversWhenUnclaimedDropExpires(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const expiresIn = 2 * time.Hour
		backend := &miningBackend{claimReplies: []claimReply{claimFailed}, claimableTo: time.Now().Add(expiresIn)}
		startMining(t, backend, 10)
		assertHealthy(t, backend.healthAfter(settledBy))

		// 刷新一直失败时，过期也要能看出来
		backend.change(func() { backend.refreshFails = true })
		assertUnhealthy(t, backend.healthAfter(expiresIn-settledBy-justBefore), "Facemask")
		assertHealthy(t, backend.healthAfter(2*justBefore))
	})
}

func TestHealthIgnoresOccasionalClaimFailure(t *testing.T) {
	t.Parallel()
	for name, replies := range map[string][]claimReply{
		"失败一次后领取成功": {claimFailed, claimGranted},
		"一直未发放":     {claimWithheld},
		"未发放期间偶尔失败": {claimFailed, claimWithheld, claimFailed, claimWithheld},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := &miningBackend{claimReplies: replies, claimableTo: time.Now().Add(23 * time.Hour)}
				startMining(t, backend, 10)
				for range 3 * 60 {
					assertHealthy(t, backend.healthAfter(time.Minute))
				}
				if len(backend.claimReplies) != 1 {
					t.Fatalf("前置条件: 答复应已用到最后一个，还剩 %d 个", len(backend.claimReplies))
				}
			})
		})
	}
}
