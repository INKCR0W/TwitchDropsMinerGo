package scheduler

import (
	"testing"
	"time"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/domain"
)

const skippedGameMessage = "scheduler.priority_game_skipped_"

type campaignChange func(*domain.CampaignSpec)

// rustCampaign 默认已关联、正在进行，有一个还要看 30 分钟的普通掉宝
func rustCampaign(t *testing.T, id string, changes ...campaignChange) *domain.DropsCampaign {
	t.Helper()
	now := testTime()
	spec := campaignSpec(now, id, domain.Game{ID: 1, Name: "Rust"}, now.Add(-time.Hour), now.Add(48*time.Hour), nil)
	spec.LinkURL = "https://example.com/" + id
	for _, change := range changes {
		change(&spec)
	}
	return mustCampaign(t, spec)
}

func unlinked(spec *domain.CampaignSpec) {
	spec.Linked = false
}

func withoutLinkURL(spec *domain.CampaignSpec) {
	spec.LinkURL = ""
}

func claimed(spec *domain.CampaignSpec) {
	spec.Drops[0].IsClaimed = true
}

func withBadge(spec *domain.CampaignSpec) {
	spec.Drops[0].Benefits[0].Type = domain.BenefitTypeBadge
}

func openBetween(from time.Duration, to time.Duration) campaignChange {
	return func(spec *domain.CampaignSpec) {
		spec.StartsAt, spec.EndsAt = testTime().Add(from), testTime().Add(to)
		spec.Drops[0].StartsAt, spec.Drops[0].EndsAt = spec.StartsAt, spec.EndsAt
	}
}

// withLaterDrops 追加依次在指定时长后开放的掉宝
func withLaterDrops(delays ...time.Duration) campaignChange {
	return func(spec *domain.CampaignSpec) {
		for _, delay := range delays {
			drop := spec.Drops[0]
			drop.ID += "-" + delay.String()
			drop.IsClaimed = false
			drop.StartsAt = testTime().Add(delay)
			spec.Drops = append(spec.Drops, drop)
		}
	}
}

func planGames(t *testing.T, scheduler *Scheduler, campaigns ...*domain.DropsCampaign) {
	t.Helper()
	scheduler.snapshot = snapshotFromCampaigns(campaigns...)
	if next := scheduler.handleGamesUpdate(t.Context()); next != StateChannelsCleanup {
		t.Fatalf("规划后应进入 CHANNELS_CLEANUP: %s", next)
	}
}

func TestPlanningExplainsSkippedPriorityGame(t *testing.T) {
	t.Parallel()

	allModes := []config.PriorityMode{config.PriorityOnly, config.EndingSoonest, config.LowAvailabilityFirst, config.SmartBalance}
	smartOnly := []config.PriorityMode{config.SmartBalance}
	tooLate := openBetween(-time.Hour, 20*time.Minute)
	upcoming := openBetween(time.Hour, 48*time.Hour)

	for name, test := range map[string]struct {
		modes     []config.PriorityMode
		badges    bool
		exclude   []string
		campaigns []*domain.DropsCampaign
		want      []string
	}{
		"未关联": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", unlinked)},
			want:      []string{"level=WARN", "scheduler.priority_game_skipped_unlinked", "campaign=kickoff", "link_url=https://example.com/kickoff", "ends_at=2026-04-13T08:00:00.000Z"},
		},
		"未关联的活动还没开始": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", unlinked, upcoming)},
			want:      []string{"level=WARN", "scheduler.priority_game_skipped_unlinked", "campaign=kickoff"},
		},
		"徽章活动没开开关": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "badge", unlinked, withBadge)},
			want:      []string{"level=WARN", "scheduler.priority_game_skipped_badges_disabled", "campaign=badge", "ends_at="},
		},
		"徽章活动开了开关": {
			modes:     allModes,
			badges:    true,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "badge", unlinked, withBadge)},
		},
		"已挂完": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", claimed)},
			want:      []string{"level=INFO", "scheduler.priority_game_skipped_nothing_left"},
		},
		"未关联但已挂完": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", unlinked, claimed)},
			want:      []string{"level=INFO", "scheduler.priority_game_skipped_nothing_left"},
		},
		"来不及挂完": {
			modes:     smartOnly,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", tooLate)},
			want:      []string{"level=INFO", "scheduler.priority_game_skipped_too_late", "campaign=kickoff"},
		},
		"未关联且来不及挂完": {
			modes:     smartOnly,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", unlinked, tooLate)},
			want:      []string{"level=INFO", "scheduler.priority_game_skipped_too_late"},
		},
		"其他模式不因来不及而跳过": {
			modes:     []config.PriorityMode{config.PriorityOnly, config.EndingSoonest, config.LowAvailabilityFirst},
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", tooLate)},
		},
		"活动还没开始": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", upcoming)},
			want:      []string{"level=INFO", "scheduler.priority_game_skipped_not_open", "campaign=kickoff", "starts_at=2026-04-11T09:00:00.000Z"},
		},
		"下一批掉宝还没开放": {
			modes: allModes,
			campaigns: []*domain.DropsCampaign{
				rustCampaign(t, "much-later", openBetween(40*time.Hour, 48*time.Hour)),
				rustCampaign(t, "weekly", claimed, withLaterDrops(30*time.Hour, 6*time.Hour, 20*time.Hour)),
			},
			want: []string{"level=INFO", "scheduler.priority_game_skipped_not_open", "campaign=weekly", "starts_at=2026-04-11T14:00:00.000Z"},
		},
		"只有订阅才能拿的掉宝": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "sub", func(spec *domain.CampaignSpec) { spec.Drops[0].RequiredMinutes = 0 })},
			want:      []string{"level=INFO", "scheduler.priority_game_skipped_nothing_left"},
		},
		"没有活动": {
			modes: allModes,
			want:  []string{"level=INFO", "scheduler.priority_game_skipped_no_campaign"},
		},
		"活动已结束": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "ended", openBetween(-2*time.Hour, -time.Hour))},
			want:      []string{"level=INFO", "scheduler.priority_game_skipped_no_campaign"},
		},
		"同时在排除列表": {
			modes:     allModes,
			exclude:   []string{"RUST"},
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff")},
			want:      []string{"level=WARN", "scheduler.priority_game_skipped_excluded"},
		},
		"多个活动时先说未关联": {
			modes: allModes,
			campaigns: []*domain.DropsCampaign{
				rustCampaign(t, "finished", claimed),
				rustCampaign(t, "badge", withBadge),
				rustCampaign(t, "autumn", unlinked, openBetween(24*time.Hour, 72*time.Hour)),
				rustCampaign(t, "kickoff", unlinked),
				rustCampaign(t, "upcoming", upcoming),
			},
			want: []string{"level=WARN", "scheduler.priority_game_skipped_unlinked", "campaign=kickoff"},
		},
		"多个活动时先说没开开关": {
			modes: smartOnly,
			campaigns: []*domain.DropsCampaign{
				rustCampaign(t, "too-late", tooLate),
				rustCampaign(t, "badge", withBadge),
			},
			want: []string{"level=WARN", "scheduler.priority_game_skipped_badges_disabled"},
		},
		"当前活动来不及挂完，下个还没开始": {
			modes: smartOnly,
			campaigns: []*domain.DropsCampaign{
				rustCampaign(t, "upcoming", upcoming),
				rustCampaign(t, "too-late", tooLate),
			},
			want: []string{"level=INFO", "scheduler.priority_game_skipped_too_late", "campaign=too-late"},
		},
		"当前活动已挂完，下个还没开始": {
			modes: allModes,
			campaigns: []*domain.DropsCampaign{
				rustCampaign(t, "finished", claimed),
				rustCampaign(t, "upcoming", upcoming),
			},
			want: []string{"level=INFO", "scheduler.priority_game_skipped_not_open", "campaign=upcoming"},
		},
		"当前活动已挂完，上个已结束": {
			modes: allModes,
			campaigns: []*domain.DropsCampaign{
				rustCampaign(t, "ended", openBetween(-2*time.Hour, -time.Hour)),
				rustCampaign(t, "finished", claimed),
			},
			want: []string{"level=INFO", "scheduler.priority_game_skipped_nothing_left"},
		},
		"有一个活动能挂": {
			modes:     allModes,
			campaigns: []*domain.DropsCampaign{rustCampaign(t, "kickoff", unlinked), rustCampaign(t, "ready")},
		},
	} {
		for _, mode := range test.modes {
			t.Run(name+"/"+string(mode), func(t *testing.T) {
				t.Parallel()
				logs := &logBuffer{}
				planGames(t, newTestScheduler(t, testSchedulerOptions{
					logger: logs.logger(),
					settings: config.Settings{
						PriorityMode:       mode,
						Priority:           []string{"rust"},
						Exclude:            test.exclude,
						EnableBadgesEmotes: test.badges,
					},
				}), test.campaigns...)

				if test.want == nil {
					assertLogCount(t, logs, 0, skippedGameMessage)
					return
				}
				assertLogCount(t, logs, 1, skippedGameMessage)
				assertLogCount(t, logs, 1, append(test.want, skippedGameMessage, "game=rust")...)
			})
		}
	}
}

func TestPlanningOmitsMissingLinkURL(t *testing.T) {
	t.Parallel()
	logs := &logBuffer{}
	planGames(t, newTestScheduler(t, testSchedulerOptions{
		logger:   logs.logger(),
		settings: config.Settings{PriorityMode: config.PriorityOnly, Priority: []string{"Rust"}},
	}), rustCampaign(t, "kickoff", unlinked, withoutLinkURL))

	assertLogCount(t, logs, 1, skippedGameMessage, "scheduler.priority_game_skipped_unlinked")
	assertLogCount(t, logs, 0, "link_url")
}

func TestPlanningExplainsOnlyPriorityGames(t *testing.T) {
	t.Parallel()
	other := func(spec *domain.CampaignSpec) { spec.Game = domain.Game{ID: 2, Name: "Apex Legends"} }
	logs := &logBuffer{}
	planGames(t, newTestScheduler(t, testSchedulerOptions{
		logger:   logs.logger(),
		settings: config.Settings{PriorityMode: config.EndingSoonest, Priority: []string{"Rust", "Dota 2"}},
	}), rustCampaign(t, "other", unlinked, other), rustCampaign(t, "kickoff", unlinked))

	assertLogCount(t, logs, 2, skippedGameMessage)
	assertLogCount(t, logs, 1, skippedGameMessage, "game=Rust", "campaign=kickoff")
	assertLogCount(t, logs, 1, skippedGameMessage, `game="Dota 2"`, "scheduler.priority_game_skipped_no_campaign")
}

func TestSkippedPriorityGameIsExplainedAgainOnlyAfterChange(t *testing.T) {
	t.Parallel()
	logs := &logBuffer{}
	options := testSchedulerOptions{
		logger:   logs.logger(),
		settings: config.Settings{PriorityMode: config.PriorityOnly, Priority: []string{"Rust"}},
	}
	scheduler := newTestScheduler(t, options)
	explained := 0
	refresh := func(want []string, campaigns ...*domain.DropsCampaign) {
		t.Helper()
		before := logs.String()
		planGames(t, scheduler, campaigns...)
		added := &logBuffer{}
		added.buf.WriteString(logs.String()[len(before):])
		if want != nil {
			explained++
			assertLogCount(t, added, 1, append(want, skippedGameMessage)...)
		}
		assertLogCount(t, logs, explained, skippedGameMessage)
	}

	refresh([]string{"link_url=https://example.com/kickoff"}, rustCampaign(t, "kickoff", unlinked))
	refresh(nil, rustCampaign(t, "kickoff", unlinked, claimed, withLaterDrops(6*time.Hour)))
	refresh(nil, rustCampaign(t, "same-time", unlinked, withoutLinkURL), rustCampaign(t, "kickoff", unlinked), rustCampaign(t, "finished", claimed))

	refresh(nil, rustCampaign(t, "kickoff"))
	refresh([]string{"link_url=https://example.com/kickoff"}, rustCampaign(t, "kickoff", unlinked))
	refresh([]string{"link_url=https://example.com/second"}, rustCampaign(t, "second", unlinked))

	refresh([]string{"scheduler.priority_game_skipped_nothing_left"}, rustCampaign(t, "kickoff", claimed), rustCampaign(t, "second", claimed))
	refresh(nil, rustCampaign(t, "second", claimed))

	scheduler = newTestScheduler(t, options)
	refresh([]string{"scheduler.priority_game_skipped_nothing_left"}, rustCampaign(t, "second", claimed))
	refresh(nil, rustCampaign(t, "second", claimed))
}
