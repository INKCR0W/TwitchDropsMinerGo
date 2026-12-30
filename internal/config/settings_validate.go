package config

import (
	"net/url"
	"strconv"
	"strings"

	"twitchdropsminergo/internal/i18n"
)

func (s *Settings) Validate() error {
	if s == nil {
		return i18n.Error("config.settings_required")
	}

	defaults := DefaultSettings()

	language, err := parseLanguage(s.Language)
	if err != nil {
		return err
	}
	s.Language = language

	s.Proxy = strings.TrimSpace(s.Proxy)
	if _, err := ParseProxyURL(s.Proxy); err != nil {
		return err
	}

	s.Priority = normalizeStringList(s.Priority)
	s.Exclude = normalizeStringList(s.Exclude)

	if s.ConnectionQuality < 1 || s.ConnectionQuality > 6 {
		return i18n.Error("config.connection_quality_out_of_range")
	}

	if s.PriorityMode == "" {
		s.PriorityMode = defaults.PriorityMode
	}
	switch s.PriorityMode {
	case PriorityOnly, EndingSoonest, LowAvailabilityFirst, SmartBalance:
	default:
		return i18n.Error("config.priority_mode_unsupported", "mode", strconv.Quote(string(s.PriorityMode)))
	}

	if s.SmartPrioritySafetyMinutes < 0 {
		return i18n.Error("config.smart_priority_safety_minutes_negative")
	}
	if s.SmartPrioritySafetyMinutes == 0 {
		s.SmartPrioritySafetyMinutes = defaults.SmartPrioritySafetyMinutes
	}

	if s.WatchStallMinutes < 0 {
		return i18n.Error("config.watch_stall_minutes_negative")
	}

	s.Log.Level = strings.ToLower(strings.TrimSpace(s.Log.Level))
	if s.Log.Level == "" {
		s.Log.Level = defaults.Log.Level
	}
	switch s.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		return i18n.Error("config.log_level_unsupported", "level", strconv.Quote(s.Log.Level))
	}

	s.Log.Format = strings.ToLower(strings.TrimSpace(s.Log.Format))
	if s.Log.Format == "" {
		s.Log.Format = defaults.Log.Format
	}
	switch s.Log.Format {
	case "text", "json":
	default:
		return i18n.Error("config.log_format_unsupported", "format", strconv.Quote(s.Log.Format))
	}

	if s.Log.MaxSizeBytes < 0 {
		return i18n.Error("config.log_max_size_negative")
	}
	if s.Log.MaxBackups < 0 {
		return i18n.Error("config.log_max_backups_negative")
	}

	return nil
}

func parseLanguage(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	language, ok := i18n.Normalize(raw)
	if !ok {
		supported := append([]string{i18n.Auto}, i18n.Languages()...)
		return "", i18n.Error("config.language_unsupported", "language", strconv.Quote(raw), "supported", strings.Join(supported, ", "))
	}
	return language, nil
}

func normalizeStringList(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}

	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}

	return normalized
}

func sanitizeProxyURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}

	parsed.User = nil
	return parsed.String()
}
