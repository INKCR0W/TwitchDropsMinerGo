package rewards

import (
	"path/filepath"
	"testing"
	"time"

	"twitchdropsminergo/internal/storage/storagetest"
)

func TestFileStoreFailedSaveKeepsCompletionAndIsRetried(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 31, 13, 0, 0, 0, time.UTC)
	expires := now.Add(time.Hour)
	for name, retry := range map[string]func(*FileStore) error{
		"其他活动的记录": func(store *FileStore) error {
			_, err := store.RecordPartialProgress("reward:other", "reward:drop", 1, now, expires)
			return err
		},
		"没有过期记录的清理": func(store *FileStore) error {
			_, err := store.PruneExpired(now, time.Hour)
			return err
		},
		"停机前补写": (*FileStore).Flush,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, path := newTestStore(t)
			if _, err := store.RecordPartialProgress("reward:campaign", "reward:drop", 4, now, expires); err != nil {
				t.Fatal(err)
			}
			restore := storagetest.BlockSaves(t, path)
			progress, err := store.RecordCompletion("reward:campaign", "reward:drop", 5, now, expires)
			if err == nil {
				t.Fatal("写盘失败时应返回错误")
			}
			if kept := store.Snapshot()["reward:campaign"]; kept != progress || kept.MinutesWatched != 5 || kept.CompletedAt.IsZero() {
				t.Fatalf("写盘失败不应丢掉内存里的完成状态: returned=%#v kept=%#v", progress, kept)
			}
			if err := retry(store); err == nil {
				t.Fatal("仍有内容没写进磁盘时应返回错误")
			}

			restore()
			if err := retry(store); err != nil {
				t.Fatalf("恢复后补写失败: %v", err)
			}
			if saved := reopenedProgress(t, path)["reward:campaign"]; saved != progress {
				t.Fatalf("恢复后应补写完成状态: got=%#v want=%#v", saved, progress)
			}
		})
	}
}

func TestFileStoreFailedPruneIsRetried(t *testing.T) {
	t.Parallel()

	store, path := newTestStore(t)
	now := time.Date(2026, 5, 31, 13, 0, 0, 0, time.UTC)
	if _, err := store.RecordCompletion("reward:ended", "reward:drop", 5, now, now); err != nil {
		t.Fatal(err)
	}
	restore := storagetest.BlockSaves(t, path)
	if removed, err := store.PruneExpired(now, 0); removed != 1 || err == nil {
		t.Fatalf("应报告已清理的数量和写盘错误: removed=%d err=%v", removed, err)
	}

	restore()
	if removed, err := store.PruneExpired(now, 0); removed != 0 || err != nil {
		t.Fatalf("同一条记录只应清理一次: removed=%d err=%v", removed, err)
	}
	if saved := reopenedProgress(t, path); len(saved) != 0 {
		t.Fatalf("恢复后磁盘上的过期记录也应清掉: %#v", saved)
	}
}

func newTestStore(t *testing.T) (*FileStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reward-progress.json")
	store, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return store, path
}

func reopenedProgress(t *testing.T, path string) map[string]Progress {
	t.Helper()
	store, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return store.Snapshot()
}
