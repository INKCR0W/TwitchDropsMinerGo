package runtime

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"twitchdropsminergo/internal/i18n"
)

const DefaultRootDir = "runtime"

type Layout struct {
	RootDir      string
	SettingsFile string
	StateDir     string
	StateFile    string
	CookiesFile  string
	LogsDir      string
	LogFile      string
	LockFile     string
}

func ResolveLayout(rootDir string) (Layout, error) {
	rootDir = strings.TrimSpace(rootDir)
	if rootDir == "" {
		rootDir = DefaultRootDir
	}

	absoluteRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return Layout{}, i18n.Error("runtime.resolve_absolute_path_failed", "error", err)
	}

	absoluteRoot = filepath.Clean(absoluteRoot)
	stateDir := filepath.Join(absoluteRoot, "state")
	logsDir := filepath.Join(absoluteRoot, "logs")

	return Layout{
		RootDir:      absoluteRoot,
		SettingsFile: filepath.Join(absoluteRoot, "settings.json"),
		StateDir:     stateDir,
		StateFile:    filepath.Join(stateDir, "state.json"),
		CookiesFile:  filepath.Join(stateDir, "cookies.json"),
		LogsDir:      logsDir,
		LogFile:      filepath.Join(logsDir, "miner-server.log"),
		LockFile:     filepath.Join(absoluteRoot, "lock.file"),
	}, nil
}

func (l Layout) Ensure() error {
	for _, dir := range []string{l.RootDir, l.StateDir, l.LogsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return i18n.Error("runtime.create_dir_failed", "path", strconv.Quote(dir), "error", err)
		}
	}

	return nil
}
