package rewards

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"twitchdropsminergo/internal/storage"
)

const schemaVersion = 1

type Progress struct {
	CampaignID     string    `json:"campaign_id"`
	DropID         string    `json:"drop_id"`
	MinutesWatched int       `json:"minutes_watched"`
	CompletedAt    time.Time `json:"completed_at,omitempty"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type Store interface {
	Snapshot() map[string]Progress
	RecordProgress(campaignID string, dropID string, minutesWatched int, completed bool, now time.Time) (Progress, error)
	RecordPartialProgress(campaignID string, dropID string, minutesWatched int, now time.Time, expiresAt time.Time) (Progress, error)
	RecordCompletion(campaignID string, dropID string, minutesWatched int, now time.Time, expiresAt time.Time) (Progress, error)
	PruneExpired(now time.Time, gracePeriod time.Duration) (int, error)
}

type FileStore struct {
	mu   sync.Mutex
	path string
	data persistedProgress
}

type persistedProgress struct {
	SchemaVersion int                 `json:"schema_version"`
	Progress      map[string]Progress `json:"progress"`
}

func NewFileStore(path string) (*FileStore, error) {
	return newFileStore(path, storage.LoadJSONFile[persistedProgress])
}

func newFileStore(path string, load func(string, persistedProgress) (persistedProgress, error)) (*FileStore, error) {
	store := &FileStore{path: strings.TrimSpace(path)}
	if store.path == "" {
		return nil, fmt.Errorf("reward 进度文件路径不能为空")
	}
	data, err := load(store.path, defaultPersistedProgress())
	if err != nil {
		if !errors.Is(err, storage.ErrCorrupt) {
			return nil, fmt.Errorf("加载 reward 进度失败: %w", err)
		}
		if !backupCorruptProgressFile(store.path) && !backupCorruptProgressFile(store.path+".bak") {
			return nil, fmt.Errorf("加载 reward 进度失败: %w", err)
		}
		data = defaultPersistedProgress()
	}
	store.data = normalizePersistedProgress(data)
	return store, nil
}

func (s *FileStore) Snapshot() map[string]Progress {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneProgressMap(s.data.Progress)
}

func (s *FileStore) RecordProgress(campaignID string, dropID string, minutesWatched int, completed bool, now time.Time) (Progress, error) {
	return s.recordProgress(campaignID, dropID, minutesWatched, completed, now, time.Time{})
}

func (s *FileStore) RecordCompletion(campaignID string, dropID string, minutesWatched int, now time.Time, expiresAt time.Time) (Progress, error) {
	return s.recordProgress(campaignID, dropID, minutesWatched, true, now, expiresAt)
}

func (s *FileStore) RecordPartialProgress(campaignID string, dropID string, minutesWatched int, now time.Time, expiresAt time.Time) (Progress, error) {
	return s.recordProgress(campaignID, dropID, minutesWatched, false, now, expiresAt)
}

func (s *FileStore) recordProgress(campaignID string, dropID string, minutesWatched int, completed bool, now time.Time, expiresAt time.Time) (Progress, error) {
	if s == nil {
		return Progress{}, fmt.Errorf("reward 进度存储未初始化")
	}

	campaignID = strings.TrimSpace(campaignID)
	dropID = strings.TrimSpace(dropID)
	if campaignID == "" {
		return Progress{}, fmt.Errorf("reward campaign id 不能为空")
	}
	if dropID == "" {
		return Progress{}, fmt.Errorf("reward drop id 不能为空")
	}
	if minutesWatched < 0 {
		minutesWatched = 0
	}
	now = now.UTC()
	if !expiresAt.IsZero() {
		expiresAt = expiresAt.UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.data.Progress == nil {
		s.data.Progress = make(map[string]Progress)
	}

	previous := s.data
	previous.Progress = cloneProgressMap(s.data.Progress)
	current := s.data.Progress[campaignID]
	if current.CampaignID == "" {
		current.CampaignID = campaignID
	}
	current.DropID = dropID
	if minutesWatched > current.MinutesWatched {
		current.MinutesWatched = minutesWatched
	}
	if completed && current.CompletedAt.IsZero() {
		current.CompletedAt = now
	}
	if !expiresAt.IsZero() {
		current.ExpiresAt = expiresAt
	}
	current.UpdatedAt = now
	s.data.Progress[campaignID] = current

	if err := storage.SaveJSONFile(s.path, s.data); err != nil {
		s.data = previous
		return Progress{}, fmt.Errorf("保存 reward 进度失败: %w", err)
	}
	return current, nil
}

func (s *FileStore) PruneExpired(now time.Time, gracePeriod time.Duration) (int, error) {
	if s == nil {
		return 0, fmt.Errorf("reward 进度存储未初始化")
	}
	if gracePeriod < 0 {
		gracePeriod = 0
	}
	now = now.UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.data.Progress) == 0 {
		return 0, nil
	}

	previous := s.data
	previous.Progress = cloneProgressMap(s.data.Progress)
	removed := 0
	for campaignID, progress := range s.data.Progress {
		deadline := progress.ExpiresAt
		if deadline.IsZero() {
			deadline = progress.UpdatedAt
		}
		if deadline.IsZero() || now.Before(deadline.Add(gracePeriod)) {
			continue
		}
		delete(s.data.Progress, campaignID)
		removed++
	}
	if removed == 0 {
		return 0, nil
	}

	if err := storage.SaveJSONFile(s.path, s.data); err != nil {
		s.data = previous
		return 0, fmt.Errorf("保存 reward 进度失败: %w", err)
	}
	return removed, nil
}

func CompletedCampaignIDs(progress map[string]Progress) map[string]struct{} {
	completed := make(map[string]struct{})
	for campaignID, item := range progress {
		campaignID = strings.TrimSpace(campaignID)
		if campaignID == "" || item.CompletedAt.IsZero() {
			continue
		}
		completed[campaignID] = struct{}{}
	}
	return completed
}

func defaultPersistedProgress() persistedProgress {
	return persistedProgress{
		SchemaVersion: schemaVersion,
		Progress:      map[string]Progress{},
	}
}

func normalizePersistedProgress(data persistedProgress) persistedProgress {
	if data.SchemaVersion < schemaVersion {
		data.SchemaVersion = schemaVersion
	}
	if data.Progress == nil {
		data.Progress = make(map[string]Progress)
	}
	return data
}

func cloneProgressMap(progress map[string]Progress) map[string]Progress {
	if len(progress) == 0 {
		return nil
	}

	cloned := make(map[string]Progress, len(progress))
	for key, value := range progress {
		cloned[key] = value
	}
	return cloned
}

func backupCorruptProgressFile(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	if _, err := os.ReadFile(path); err != nil {
		return false
	}

	backupPath := path + ".bad"
	_ = os.Remove(backupPath)
	return os.Rename(path, backupPath) == nil
}
