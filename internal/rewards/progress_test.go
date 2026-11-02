package rewards

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNewFileStorePreservesFilesOnReadError(t *testing.T) {
	t.Parallel()

	for _, suffix := range []string{"", ".bak"} {
		t.Run("source="+suffix, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "reward-progress.json")
			source := path + suffix
			content := []byte(`{"schema_version":1,"progress":{"campaign":{"campaign_id":"campaign","drop_id":"drop","minutes_watched":5}}}`)
			if err := os.WriteFile(source, content, 0o600); err != nil {
				t.Fatal(err)
			}
			readErr := errors.New("transient read failure")
			store, err := newFileStore(path, func(string, persistedProgress) (persistedProgress, error) {
				return persistedProgress{}, fmt.Errorf("读取 JSON 文件失败: %w", readErr)
			})
			if store != nil || !errors.Is(err, readErr) {
				t.Errorf("应返回原始读取错误且不创建存储: store=%v, err=%v", store, err)
			}
			got, err := os.ReadFile(source)
			if err != nil || string(got) != string(content) {
				t.Errorf("读取失败不应移动或改变有效进度: data=%q, err=%v", got, err)
			}
			for _, candidate := range []string{path + ".bad", path + ".bak.bad"} {
				if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("非损坏错误不应备份为 .bad: %s, err=%v", candidate, err)
				}
			}
			if suffix == ".bak" {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("读取失败不应创建主文件: %v", err)
				}
			}
		})
	}
}

func TestFileStoreRecordProgressPersistsCompletion(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "reward-progress.json")
	now := time.Date(2026, 5, 31, 13, 0, 0, 0, time.UTC)
	store, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("NewFileStore 返回错误: %v", err)
	}

	progress, err := store.RecordProgress("reward:campaign", "reward:drop", 5, true, now)
	if err != nil {
		t.Fatalf("RecordProgress 返回错误: %v", err)
	}
	if progress.MinutesWatched != 5 || progress.CompletedAt.IsZero() {
		t.Fatalf("完成进度记录不匹配: %#v", progress)
	}

	reloaded, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("重新加载 FileStore 返回错误: %v", err)
	}
	snapshot := reloaded.Snapshot()
	if got := snapshot["reward:campaign"]; got.MinutesWatched != 5 || !got.CompletedAt.Equal(now) {
		t.Fatalf("持久化进度不匹配: %#v", got)
	}

	completed := CompletedCampaignIDs(snapshot)
	if _, ok := completed["reward:campaign"]; !ok {
		t.Fatalf("CompletedCampaignIDs 应包含已完成 reward campaign: %#v", completed)
	}
}

func TestFileStoreRecordCompletionPersistsExpiresAt(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "reward-progress.json")
	now := time.Date(2026, 5, 31, 13, 0, 0, 0, time.UTC)
	expiresAt := now.Add(24 * time.Hour)
	store, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("NewFileStore 返回错误: %v", err)
	}

	progress, err := store.RecordCompletion("reward:campaign", "reward:drop", 5, now, expiresAt)
	if err != nil {
		t.Fatalf("RecordCompletion 返回错误: %v", err)
	}
	if !progress.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("完成进度应记录过期时间: %#v", progress)
	}

	reloaded, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("重新加载 FileStore 返回错误: %v", err)
	}
	if got := reloaded.Snapshot()["reward:campaign"]; !got.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("持久化过期时间不匹配: %#v", got)
	}
}

func TestFileStorePruneExpiredRemovesOnlyExpiredRecordsWithExpiry(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "reward-progress.json")
	now := time.Date(2026, 5, 31, 13, 0, 0, 0, time.UTC)
	store, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("NewFileStore 返回错误: %v", err)
	}

	if _, err := store.RecordCompletion("reward:expired", "reward:drop-expired", 5, now.Add(-10*24*time.Hour), now.Add(-8*24*time.Hour)); err != nil {
		t.Fatalf("写入过期记录失败: %v", err)
	}
	if _, err := store.RecordCompletion("reward:fresh", "reward:drop-fresh", 5, now.Add(-time.Hour), now.Add(-6*24*time.Hour)); err != nil {
		t.Fatalf("写入宽限期内记录失败: %v", err)
	}
	if _, err := store.RecordProgress("reward:legacy-stale", "reward:drop-legacy-stale", 5, true, now.Add(-30*24*time.Hour)); err != nil {
		t.Fatalf("写入旧格式过期记录失败: %v", err)
	}
	if _, err := store.RecordProgress("reward:legacy-fresh", "reward:drop-legacy-fresh", 5, true, now.Add(-time.Hour)); err != nil {
		t.Fatalf("写入旧格式新鲜记录失败: %v", err)
	}

	removed, err := store.PruneExpired(now, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("PruneExpired 返回错误: %v", err)
	}
	if removed != 2 {
		t.Fatalf("应清理过期记录与陈旧的旧格式记录: %d", removed)
	}

	reloaded, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("重新加载 FileStore 返回错误: %v", err)
	}
	snapshot := reloaded.Snapshot()
	if _, ok := snapshot["reward:expired"]; ok {
		t.Fatalf("过期记录应被清理: %#v", snapshot)
	}
	if _, ok := snapshot["reward:fresh"]; !ok {
		t.Fatalf("宽限期内记录不应被清理: %#v", snapshot)
	}
	if _, ok := snapshot["reward:legacy-stale"]; ok {
		t.Fatalf("无 ExpiresAt 的陈旧记录应按更新时间清理, 否则文件只增不减: %#v", snapshot)
	}
	if _, ok := snapshot["reward:legacy-fresh"]; !ok {
		t.Fatalf("无 ExpiresAt 但仍在宽限期内的记录不应被清理: %#v", snapshot)
	}
}

func TestFileStoreRecordProgressDoesNotRegressMinutesOrCompletionTime(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "reward-progress.json")
	completedAt := time.Date(2026, 5, 31, 13, 0, 0, 0, time.UTC)
	store, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("NewFileStore 返回错误: %v", err)
	}

	if _, err := store.RecordProgress("reward:campaign", "reward:drop", 5, true, completedAt); err != nil {
		t.Fatalf("写入完成进度失败: %v", err)
	}
	later := completedAt.Add(time.Hour)
	progress, err := store.RecordProgress("reward:campaign", "reward:drop", 3, true, later)
	if err != nil {
		t.Fatalf("再次写入进度失败: %v", err)
	}
	if progress.MinutesWatched != 5 {
		t.Fatalf("分钟数不应回退: %#v", progress)
	}
	if !progress.CompletedAt.Equal(completedAt) {
		t.Fatalf("完成时间不应被覆盖: %#v", progress)
	}
}

func TestFileStoreRecordProgressRollsBackWhenSaveFails(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "occupied", "reward-progress.json")
	now := time.Date(2026, 5, 31, 13, 0, 0, 0, time.UTC)
	store, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("NewFileStore 返回错误: %v", err)
	}
	if _, err := store.RecordProgress("reward:campaign", "reward:drop", 1, false, now); err != nil {
		t.Fatalf("首次写入进度失败: %v", err)
	}

	occupiedDir := filepath.Dir(path)
	if err := os.Remove(path); err != nil {
		t.Fatalf("删除进度文件失败: %v", err)
	}
	if err := os.Remove(occupiedDir); err != nil {
		t.Fatalf("删除进度目录失败: %v", err)
	}
	if err := os.WriteFile(occupiedDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("写入占位文件失败: %v", err)
	}
	if _, err := store.RecordProgress("reward:campaign", "reward:drop", 5, true, now.Add(time.Minute)); err == nil {
		t.Fatal("进度目录被普通文件占用时写入应失败")
	}

	snapshot := store.Snapshot()
	if got := snapshot["reward:campaign"]; got.MinutesWatched != 1 || !got.CompletedAt.IsZero() {
		t.Fatalf("保存失败后内存状态应回滚: %#v", got)
	}
}

func TestNewFileStoreRejectsEmptyPath(t *testing.T) {
	t.Parallel()

	if _, err := NewFileStore(" "); err == nil {
		t.Fatal("空路径应返回错误，避免写入当前目录")
	}
}

func TestNewFileStoreFallsBackToEmptyProgressWhenFileIsCorrupt(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "reward-progress.json")
	if err := os.WriteFile(path, []byte("{invalid"), 0o644); err != nil {
		t.Fatalf("写入损坏进度文件失败: %v", err)
	}

	store, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("损坏进度文件应降级为空进度而不是启动失败: %v", err)
	}
	if snapshot := store.Snapshot(); len(snapshot) != 0 {
		t.Fatalf("损坏文件降级后应为空进度: %#v", snapshot)
	}
	if _, err := os.Stat(path + ".bad"); err != nil {
		t.Fatalf("损坏文件应备份为 .bad: %v", err)
	}
}

func TestNewFileStoreFallsBackToEmptyProgressWhenFileIsEmpty(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "reward-progress.json")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("写入空进度文件失败: %v", err)
	}

	store, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("空进度文件应降级为空进度而不是启动失败: %v", err)
	}
	if snapshot := store.Snapshot(); len(snapshot) != 0 {
		t.Fatalf("空文件降级后应为空进度: %#v", snapshot)
	}
	if _, err := os.Stat(path + ".bad"); err != nil {
		t.Fatalf("空文件应备份为 .bad: %v", err)
	}
}
