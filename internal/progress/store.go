// Package progress 记录 Twitch 上报过的累计观看时长
//
// badge/emote 活动的进度既不在 inventory 的 self 字段里, 也不在 gameEventDrops 里, 只有观看时的
// dropCurrentSession 会回报, 不落盘的话每次刷新 inventory 都会重新去挂已经完成的活动
package progress

import (
	"sort"
	"strings"
	"sync"
	"time"

	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/storage"
)

type Entry struct {
	CampaignID     string    `json:"campaign_id"`
	DropID         string    `json:"drop_id"`
	MinutesWatched int       `json:"minutes_watched"`
	ExpiresAt      time.Time `json:"expires_at,omitzero"`
}

// FileStore 以内存为准，返回保存错误时改动仍然生效，由下一次 Record、PruneExpired 或 Flush 补写
type FileStore struct {
	mu         sync.Mutex
	file       *storage.WriteBack
	data       persisted
	quarantine *storage.Quarantine
}

type persisted struct {
	Entries map[string]Entry `json:"entries"`
}

func NewFileStore(path string) (*FileStore, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, i18n.Error("progress.path_required")
	}

	data, quarantine, err := storage.LoadOrQuarantine(path, persisted{})
	if err != nil {
		return nil, i18n.Error("progress.load_failed", "error", err)
	}
	if data.Entries == nil {
		data.Entries = make(map[string]Entry)
	}
	return &FileStore{file: storage.NewWriteBack(path), data: data, quarantine: quarantine}, nil
}

// Quarantine 返回打开时隔离的损坏文件，nil 表示数据正常加载
func (s *FileStore) Quarantine() *storage.Quarantine {
	return s.quarantine
}

func (s *FileStore) Snapshot() []Entry {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	entries := make([]Entry, 0, len(s.data.Entries))
	for _, entry := range s.data.Entries {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i int, j int) bool {
		if entries[i].CampaignID != entries[j].CampaignID {
			return entries[i].CampaignID < entries[j].CampaignID
		}
		return entries[i].DropID < entries[j].DropID
	})
	return entries
}

func (s *FileStore) Record(campaignID string, dropID string, minutesWatched int, expiresAt time.Time) error {
	if s == nil {
		return i18n.Error("progress.store_not_initialized")
	}

	campaignID = strings.TrimSpace(campaignID)
	dropID = strings.TrimSpace(dropID)
	if campaignID == "" || dropID == "" {
		return i18n.Error("progress.id_missing")
	}
	if expiresAt.IsZero() {
		return i18n.Error("progress.expiry_missing")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key := entryKey(campaignID, dropID)
	if minutesWatched > s.data.Entries[key].MinutesWatched {
		s.data.Entries[key] = Entry{
			CampaignID:     campaignID,
			DropID:         dropID,
			MinutesWatched: minutesWatched,
			ExpiresAt:      expiresAt.UTC(),
		}
		s.file.MarkChanged()
	}
	return s.flushLocked()
}

func (s *FileStore) PruneExpired(now time.Time) (int, error) {
	if s == nil {
		return 0, i18n.Error("progress.store_not_initialized")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now = now.UTC()
	removed := 0
	for key, entry := range s.data.Entries {
		if !now.Before(entry.ExpiresAt) {
			delete(s.data.Entries, key)
			removed++
		}
	}
	if removed > 0 {
		s.file.MarkChanged()
	}
	return removed, s.flushLocked()
}

// Flush 补写之前保存失败的内容
func (s *FileStore) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushLocked()
}

func (s *FileStore) flushLocked() error {
	if err := s.file.Flush(s.data); err != nil {
		return i18n.Error("progress.save_failed", "error", err)
	}
	return nil
}

func entryKey(campaignID string, dropID string) string {
	return campaignID + "#" + dropID
}
