package logging

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"twitchdropsminergo/internal/config"
	"twitchdropsminergo/internal/i18n"
)

func New(settings config.LoggingSettings, logFile string) (*slog.Logger, func() error, error) {
	level, err := parseLevel(settings.Level)
	if err != nil {
		return nil, nil, err
	}

	writer := io.Writer(os.Stdout)
	closeFn := func() error { return nil }
	if settings.FileEnabled {
		if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
			return nil, nil, i18n.Error("logging.create_dir_failed", "error", err)
		}

		file, err := newRotatingFile(logFile, settings.MaxSizeBytes, settings.MaxBackups)
		if err != nil {
			return nil, nil, i18n.Error("logging.open_failed", "error", err)
		}

		writer = &logOutput{stdout: os.Stdout, file: file, stderr: os.Stderr}
		closeFn = file.Close
	}

	options := &slog.HandlerOptions{
		AddSource: settings.AddSource,
		Level:     level,
	}

	var handler slog.Handler
	switch settings.Format {
	case "json":
		handler = slog.NewJSONHandler(writer, options)
	default:
		handler = slog.NewTextHandler(writer, options)
	}

	return slog.New(i18n.NewHandler(handler)), closeFn, nil
}

func parseLevel(level string) (slog.Level, error) {
	switch level {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, i18n.Error("logging.level_unsupported", "level", strconv.Quote(level))
	}
}
