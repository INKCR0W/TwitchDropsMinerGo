package main

import (
	"log/slog"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/i18n"
)

func syncSettingsFile(logger *slog.Logger, path string, settings config.Settings) {
	switch outcome, err := config.EnsureFile(path, settings); {
	case err != nil:
		logger.Warn("cli.update_settings_failed", "error", err)
	case outcome == config.EnsureCreated:
		logger.Info("cli.settings_created")
		if backup := config.BackupBeside(path); backup != "" {
			logger.Warn("cli.settings_backup_unused", "path", path, "backup", backup)
		}
	case outcome == config.EnsureUpdated:
		logger.Info("cli.settings_format_updated")
	}
}

// selectConfiguredLanguage 按配置选择语言，读不到时沿用系统语言，错误由启动流程报告
func selectConfiguredLanguage(path string) {
	if language, err := config.LoadLanguage(path); err == nil {
		i18n.Select(language)
	}
}
