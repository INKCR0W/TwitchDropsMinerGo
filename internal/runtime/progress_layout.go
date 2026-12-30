package runtime

import (
	"path/filepath"
	"strconv"

	"twitchdropsminergo/internal/i18n"
)

type ProgressFiles struct {
	RewardsFile  string
	ProgressFile string
}

func (l Layout) ProgressFilesForUser(userID int64) (ProgressFiles, error) {
	if userID <= 0 {
		return ProgressFiles{}, i18n.Error("runtime.progress_requires_user")
	}
	accountDir := filepath.Join(l.StateDir, "accounts", strconv.FormatInt(userID, 10))
	return ProgressFiles{
		RewardsFile:  filepath.Join(accountDir, "rewards.json"),
		ProgressFile: filepath.Join(accountDir, "progress.json"),
	}, nil
}
