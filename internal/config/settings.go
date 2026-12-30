package config

import (
	"bytes"
	"os"
	"strconv"
	"strings"

	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/secure"
	"twitchdropsminergo/internal/storage"
)

type PriorityMode string

const (
	PriorityOnly         PriorityMode = "priority_only"
	EndingSoonest        PriorityMode = "ending_soonest"
	LowAvailabilityFirst PriorityMode = "low_availability_first"
	SmartBalance         PriorityMode = "smart_balance"
)

// DefaultSmartPrioritySafetyMinutes 是 smart_balance 下允许非 priority 游戏插队前,
// 每个 priority 游戏必须保留的最小富余时间(分钟)。只有当所有 priority 游戏的富余
// 时间都不低于该值时,才允许更紧急的非 priority 游戏插队;从而保证 priority 游戏
// 可以晚挖但不会因插队而来不及完成。
const DefaultSmartPrioritySafetyMinutes = 120

const DefaultWatchStallMinutes = 10

type LoggingSettings struct {
	Level        string `json:"level"`
	Format       string `json:"format"`
	FileEnabled  bool   `json:"file_enabled"`
	AddSource    bool   `json:"add_source"`
	MaxSizeBytes int64  `json:"max_size_bytes"`
	MaxBackups   int    `json:"max_backups"`
}

type Store interface {
	Load() (Settings, error)
}

type FileStore struct {
	path string
}

type Settings struct {
	Language           string       `json:"language"`
	Proxy              string       `json:"proxy"`
	Exclude            []string     `json:"exclude"`
	Priority           []string     `json:"priority"`
	ConnectionQuality  int          `json:"connection_quality"`
	EnableBadgesEmotes bool         `json:"enable_badges_emotes"`
	PriorityMode       PriorityMode `json:"priority_mode"`

	SmartPrioritySafetyMinutes int             `json:"smart_priority_safety_minutes"`
	WatchStallMinutes          int             `json:"watch_stall_minutes"`
	Log                        LoggingSettings `json:"log"`
}

func DefaultSettings() Settings {
	return Settings{
		Language:                   i18n.Auto,
		Exclude:                    []string{},
		Priority:                   []string{},
		ConnectionQuality:          1,
		PriorityMode:               PriorityOnly,
		SmartPrioritySafetyMinutes: DefaultSmartPrioritySafetyMinutes,
		WatchStallMinutes:          DefaultWatchStallMinutes,
		Log: LoggingSettings{
			Level:        "info",
			Format:       "text",
			FileEnabled:  true,
			AddSource:    false,
			MaxSizeBytes: 10 * 1024 * 1024,
			MaxBackups:   3,
		},
	}
}

func NewFileStore(path string) *FileStore {
	return &FileStore{path: strings.TrimSpace(path)}
}

func (s Settings) Clone() Settings {
	cloned := s
	cloned.Exclude = append([]string(nil), s.Exclude...)
	cloned.Priority = append([]string(nil), s.Priority...)
	return cloned
}

func (s Settings) Sanitized() Settings {
	sanitized := s.Clone()
	sanitized.Proxy = sanitizeProxyURL(sanitized.Proxy)
	return sanitized
}

func (s Settings) IsZero() bool {
	return s.Language == "" &&
		s.Proxy == "" &&
		len(s.Exclude) == 0 &&
		len(s.Priority) == 0 &&
		s.ConnectionQuality == 0 &&
		!s.EnableBadgesEmotes &&
		s.PriorityMode == "" &&
		s.SmartPrioritySafetyMinutes == 0 &&
		s.WatchStallMinutes == 0 &&
		s.Log == (LoggingSettings{})
}

func (f *FileStore) Load() (Settings, error) {
	return Load(f.path)
}

func Load(path string) (Settings, error) {
	settings, err := storage.LoadUserFile(path, DefaultSettings())
	if err != nil {
		if backup := BackupBeside(path); backup != "" {
			return Settings{}, i18n.Error("config.read_failed_beside_backup", "error", err, "backup", strconv.Quote(backup))
		}
		return Settings{}, i18n.Error("config.read_failed", "error", err)
	}

	if err := settings.Validate(); err != nil {
		return Settings{}, err
	}

	return settings, nil
}

// LoadLanguage 只读取语言设置，其他字段写错时仍能按用户的语言报告
func LoadLanguage(path string) (string, error) {
	settings, err := storage.LoadUserFile(path, struct {
		Language string `json:"language"`
	}{})
	if err != nil {
		return "", err
	}
	return parseLanguage(settings.Language)
}

func writeSettings(path string, settings Settings) error {
	if err := storage.SaveUserFile(path, settings); err != nil {
		return i18n.Error("config.write_failed", "error", err)
	}

	_ = secure.HardenFile(path)

	return nil
}

// BackupBeside 返回配置文件旁 .bak 的路径，没有时为空；它属于用户，只用于提示，不读取也不改动
func BackupBeside(path string) string {
	backup := path + ".bak"
	if _, err := os.Stat(backup); err != nil {
		return ""
	}
	return backup
}

type EnsureOutcome int

const (
	EnsureUnchanged EnsureOutcome = iota
	EnsureCreated
	EnsureUpdated
)

func EnsureFile(path string, settings Settings) (EnsureOutcome, error) {
	if err := settings.Validate(); err != nil {
		return EnsureUnchanged, err
	}

	want, err := storage.MarshalJSONFile(settings)
	if err != nil {
		return EnsureUnchanged, i18n.Error("config.encode_failed", "error", err)
	}

	current, err := os.ReadFile(path)
	if err == nil && bytes.Equal(current, want) {
		return EnsureUnchanged, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return EnsureUnchanged, i18n.Error("config.read_failed", "error", err)
	}

	existed := err == nil
	if err := writeSettings(path, settings); err != nil {
		return EnsureUnchanged, err
	}
	if existed {
		return EnsureUpdated, nil
	}
	return EnsureCreated, nil
}
