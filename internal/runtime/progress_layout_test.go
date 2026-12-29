package runtime

import (
	"testing"
	"time"

	"twitchdropsminergo/internal/progress"
	"twitchdropsminergo/internal/rewards"
)

func TestAccountProgressRejectsUnverifiedIdentity(t *testing.T) {
	layout, err := ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, userID := range []int64{0, -1} {
		if _, err := layout.ProgressFilesForUser(userID); err == nil {
			t.Fatalf("无效用户 ID %d 不应得到进度路径", userID)
		}
	}
}

func TestAccountProgressSurvivesSwitchAndRestart(t *testing.T) {
	layout, err := ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	a, err := layout.ProgressFilesForUser(101)
	if err != nil {
		t.Fatal(err)
	}
	watch, reward := openProgressFiles(t, a)
	if err := watch.Record("ordinary", "drop", 20, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := reward.RecordPartialProgress("partial", "partial-drop", 4, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := reward.RecordCompletion("complete", "complete-drop", 5, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	b, err := layout.ProgressFilesForUser(202)
	if err != nil {
		t.Fatal(err)
	}
	bWatch, bReward := openProgressFiles(t, b)
	if len(bWatch.Snapshot()) != 0 || len(bReward.Snapshot()) != 0 {
		t.Fatalf("账号 B 继承了 A 的记录: watch=%v rewards=%v", bWatch.Snapshot(), bReward.Snapshot())
	}
	if err := bWatch.Record("ordinary", "drop", 1, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	reopened, err := ResolveLayout(layout.RootDir)
	if err != nil {
		t.Fatal(err)
	}
	aAgain, err := reopened.ProgressFilesForUser(101)
	if err != nil {
		t.Fatal(err)
	}
	aWatch, aReward := openProgressFiles(t, aAgain)
	if entries := aWatch.Snapshot(); len(entries) != 1 || entries[0].MinutesWatched != 20 {
		t.Fatalf("账号 A 重启后进度不匹配: %v", entries)
	}
	entries := aReward.Snapshot()
	if len(entries) != 2 || entries["partial"].MinutesWatched != 4 || entries["complete"].CompletedAt.IsZero() {
		t.Fatalf("账号 A 的部分/完成奖励记录不匹配: %v", entries)
	}
}

func openProgressFiles(t *testing.T, files ProgressFiles) (*progress.FileStore, *rewards.FileStore) {
	t.Helper()
	watch, err := progress.NewFileStore(files.ProgressFile)
	if err != nil {
		t.Fatal(err)
	}
	reward, err := rewards.NewFileStore(files.RewardsFile)
	if err != nil {
		t.Fatal(err)
	}
	return watch, reward
}
