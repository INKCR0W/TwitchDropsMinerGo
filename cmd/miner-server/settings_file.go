package main

import (
	"log/slog"

	"twitchdropsminergo/internal/config"
)

func syncSettingsFile(logger *slog.Logger, path string, settings config.Settings) {
	switch outcome, err := config.EnsureFile(path, settings); {
	case err != nil:
		logger.Warn("更新配置文件失败,沿用内存配置继续", "error", err)
	case outcome == config.EnsureCreated:
		logger.Info("已创建配置文件")
		if backup := config.BackupBeside(path); backup != "" {
			logger.Warn("新配置使用默认值，旁边的备份未被使用；需要恢复时请停止程序，用备份替换配置文件", "path", path, "backup", backup)
		}
	case outcome == config.EnsureUpdated:
		logger.Info("配置文件已更新为当前版本的格式")
	}
}
