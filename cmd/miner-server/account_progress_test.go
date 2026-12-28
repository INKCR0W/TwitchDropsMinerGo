package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"twitchdropsminergo/internal/progress"
	"twitchdropsminergo/internal/rewards"
	"twitchdropsminergo/internal/runtime"
	"twitchdropsminergo/internal/storage/storagetest"
)

type progressLogRecord struct {
	Level        string   `json:"level"`
	Path         string   `json:"path"`
	Quarantined  []string `json:"quarantined"`
	Error        string   `json:"error"`
	RewardsFile  string   `json:"rewards_file"`
	ProgressFile string   `json:"progress_file"`
}

func openAccountProgress(t *testing.T, state *portableAuthState, layout runtime.Layout) (accountProgressStores, []progressLogRecord, error) {
	t.Helper()
	var output bytes.Buffer
	stores, err := initializeAccountProgress(t.Context(), layout, state, slog.New(slog.NewJSONHandler(&output, nil)))
	var records []progressLogRecord
	for decoder := json.NewDecoder(&output); ; {
		var record progressLogRecord
		if decodeErr := decoder.Decode(&record); decodeErr == io.EOF {
			return stores, records, err
		} else if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		records = append(records, record)
	}
}

func progressWarnings(records []progressLogRecord) []progressLogRecord {
	return slices.DeleteFunc(slices.Clone(records), func(record progressLogRecord) bool { return record.Level != "WARN" })
}

func newAccountFiles(t *testing.T, state *portableAuthState) (runtime.Layout, runtime.ProgressFiles) {
	t.Helper()
	layout, err := runtime.ResolveLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files, err := layout.ProgressFilesForUser(state.Snapshot().UserID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(files.RewardsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	return layout, files
}

func validatedPortableState(t *testing.T) *portableAuthState {
	t.Helper()
	state := newPortableFixture(t, "old-token").state
	if err := state.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return state
}

func recordBothProgress(t *testing.T, stores accountProgressStores) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := stores.rewards.RecordProgress("reward-campaign", "drop", 4, false, now); err != nil {
		t.Fatal(err)
	}
	if err := stores.watch.Record("watch-campaign", "drop", 20, now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
}

func TestAccountProgressWarnsWhenFileIsCorrupt(t *testing.T) {
	state := validatedPortableState(t)
	for _, target := range []struct {
		name string
		path func(runtime.ProgressFiles) string
	}{
		{"rewards", func(files runtime.ProgressFiles) string { return files.RewardsFile }},
		{"progress", func(files runtime.ProgressFiles) string { return files.ProgressFile }},
	} {
		for name, content := range map[string]string{"损坏": "{broken", "为空": ""} {
			t.Run(target.name+name, func(t *testing.T) {
				layout, files := newAccountFiles(t, state)
				path := target.path(files)
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}

				stores, records, err := openAccountProgress(t, state, layout)
				if err != nil {
					t.Fatalf("损坏的进度文件不应阻止启动: %v", err)
				}
				if len(stores.rewards.Snapshot()) != 0 || len(stores.watch.Snapshot()) != 0 {
					t.Fatal("损坏的进度文件应从空数据开始")
				}
				warnings := progressWarnings(records)
				if len(warnings) != 1 || warnings[0].Path != path || warnings[0].Error == "" || len(warnings[0].Quarantined) != 1 {
					t.Fatalf("应有一条带原路径、隔离路径和原因的告警: %+v", records)
				}
				if kept, err := os.ReadFile(warnings[0].Quarantined[0]); err != nil || string(kept) != content {
					t.Fatalf("告警中的隔离路径应保留原内容: data=%q err=%v", kept, err)
				}
			})
		}
	}
}

func TestAccountProgressWarnsEvenIfNextStoreFails(t *testing.T) {
	state := validatedPortableState(t)
	layout, files := newAccountFiles(t, state)
	if err := os.WriteFile(files.RewardsFile, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(files.ProgressFile, 0o755); err != nil {
		t.Fatal(err)
	}

	_, records, err := openAccountProgress(t, state, layout)
	if err == nil {
		t.Fatal("观看进度无法读取时应返回错误")
	}
	if warnings := progressWarnings(records); len(warnings) != 1 || warnings[0].Path != files.RewardsFile {
		t.Fatalf("奖励进度已被隔离，启动失败也应告警: %+v", records)
	}
}

func TestAccountProgressRestoresBackupQuietly(t *testing.T) {
	state := validatedPortableState(t)
	layout, files := newAccountFiles(t, state)
	stores, _, err := openAccountProgress(t, state, layout)
	if err != nil {
		t.Fatal(err)
	}
	recordBothProgress(t, stores)
	for _, path := range []string{files.RewardsFile, files.ProgressFile} {
		if err := os.Rename(path, path+".bak"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	stores, records, err := openAccountProgress(t, state, layout)
	if err != nil {
		t.Fatal(err)
	}
	if got := stores.rewards.Snapshot()["reward-campaign"].MinutesWatched; got != 4 {
		t.Fatalf("奖励进度应从备份恢复: %d", got)
	}
	if entries := stores.watch.Snapshot(); len(entries) != 1 || entries[0].MinutesWatched != 20 {
		t.Fatalf("观看进度应从备份恢复: %v", entries)
	}
	if warnings := progressWarnings(records); len(warnings) != 0 {
		t.Fatalf("数据完整恢复时不应告警: %+v", warnings)
	}
	entries, err := os.ReadDir(filepath.Dir(files.RewardsFile))
	if err != nil || len(entries) != 4 {
		t.Fatalf("从备份恢复时不应移动文件: entries=%v err=%v", entries, err)
	}
}

func TestAccountProgressLogsFilesInUse(t *testing.T) {
	state := validatedPortableState(t)
	layout, _ := newAccountFiles(t, state)
	stores, records, err := openAccountProgress(t, state, layout)
	if err != nil {
		t.Fatal(err)
	}
	recordBothProgress(t, stores)

	index := slices.IndexFunc(records, func(record progressLogRecord) bool { return record.RewardsFile != "" })
	if index < 0 {
		t.Fatalf("启动日志缺少进度文件路径: %+v", records)
	}
	for path, campaignID := range map[string]string{
		records[index].RewardsFile:  "reward-campaign",
		records[index].ProgressFile: "watch-campaign",
	} {
		if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), campaignID) {
			t.Errorf("日志中的路径 %q 应包含刚保存的 %s: err=%v", path, campaignID, err)
		}
	}
}

func openProgressFiles(t *testing.T, files runtime.ProgressFiles) accountProgressStores {
	t.Helper()
	reward, err := rewards.NewFileStore(files.RewardsFile)
	if err != nil {
		t.Fatal(err)
	}
	watch, err := progress.NewFileStore(files.ProgressFile)
	if err != nil {
		t.Fatal(err)
	}
	return accountProgressStores{rewards: reward, watch: watch}
}

func TestStoppedServiceSavesPendingProgress(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		rewardsRecover bool
		wantReward     int
		wantWarnings   int
	}{
		"全部恢复":      {rewardsRecover: true, wantReward: 4},
		"奖励进度仍无法保存": {wantWarnings: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			directory := t.TempDir()
			files := runtime.ProgressFiles{
				RewardsFile:  filepath.Join(directory, "rewards.json"),
				ProgressFile: filepath.Join(directory, "progress.json"),
			}
			stores := openProgressFiles(t, files)
			restoreRewards := storagetest.BlockSaves(t, files.RewardsFile)
			restoreWatch := storagetest.BlockSaves(t, files.ProgressFile)
			serviceErr := errors.New("service failed")
			service := stubRunner{run: func(ctx context.Context) error {
				<-ctx.Done()
				now := time.Now()
				_, rewardErr := stores.rewards.RecordPartialProgress("reward", "drop", 4, now, now.Add(time.Hour))
				watchErr := stores.watch.Record("watch", "drop", 20, now.Add(time.Hour), now)
				if rewardErr == nil || watchErr == nil {
					t.Errorf("磁盘不可写时应返回错误: reward=%v watch=%v", rewardErr, watchErr)
				}
				restoreWatch()
				if test.rewardsRecover {
					restoreRewards()
				}
				return serviceErr
			}}

			var output bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			flusher := progressFlusher{service: service, stores: stores, logger: slog.New(slog.NewTextHandler(&output, nil))}
			if err := flusher.Run(ctx); !errors.Is(err, serviceErr) {
				t.Errorf("应返回服务自己的错误: %v", err)
			}

			saved := openProgressFiles(t, files)
			if got := saved.rewards.Snapshot()["reward"].MinutesWatched; got != test.wantReward {
				t.Errorf("磁盘上的奖励进度不匹配: got=%d want=%d", got, test.wantReward)
			}
			if entries := saved.watch.Snapshot(); len(entries) != 1 || entries[0].MinutesWatched != 20 {
				t.Errorf("停机前记录的观看进度应写进磁盘: %v", entries)
			}
			if got := strings.Count(output.String(), "level=WARN"); got != test.wantWarnings {
				t.Errorf("应有 %d 条保存失败警告: %s", test.wantWarnings, output.String())
			}
		})
	}
}
