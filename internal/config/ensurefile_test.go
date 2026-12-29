package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestEnsureFileAddsMissingKeys(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"proxy":"http://p:1"}`+"\n"), 0o600); err != nil {
		t.Fatalf("写入初始文件失败: %v", err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load 返回错误: %v", err)
	}

	outcome, err := EnsureFile(path, loaded)
	if err != nil {
		t.Fatalf("EnsureFile 返回错误: %v", err)
	}
	if outcome != EnsureUpdated {
		t.Fatalf("缺键文件应触发更新, outcome=%d", outcome)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取重写后文件失败: %v", err)
	}
	if !bytes.Contains(data, []byte(`"watch_stall_minutes"`)) {
		t.Fatalf("重写后文件缺少新键:\n%s", data)
	}

	again, err := Load(path)
	if err != nil {
		t.Fatalf("重载返回错误: %v", err)
	}
	if again.Proxy != "http://p:1" {
		t.Fatalf("重写丢失了原有值: %q", again.Proxy)
	}
	if again.WatchStallMinutes != DefaultWatchStallMinutes {
		t.Fatalf("新键未取默认值: %d", again.WatchStallMinutes)
	}
}

func TestEnsureFileNoRewriteWhenCanonical(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	if _, err := EnsureFile(path, DefaultSettings()); err != nil {
		t.Fatalf("首次 EnsureFile 返回错误: %v", err)
	}

	outcome, err := EnsureFile(path, DefaultSettings())
	if err != nil {
		t.Fatalf("EnsureFile 返回错误: %v", err)
	}
	if outcome != EnsureUnchanged {
		t.Fatalf("已规范文件不应重写, outcome=%d", outcome)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("不应产生 .bak 备份, stat err=%v", err)
	}
}

func TestEnsureFileNormalizesBeforeCompare(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	settings := DefaultSettings()
	settings.Priority = []string{"a", "a", " b "}

	first, err := EnsureFile(path, settings)
	if err != nil {
		t.Fatalf("首次 EnsureFile 返回错误: %v", err)
	}
	if first != EnsureCreated {
		t.Fatalf("文件不存在时应创建, outcome=%d", first)
	}

	second, err := EnsureFile(path, settings)
	if err != nil {
		t.Fatalf("二次 EnsureFile 返回错误: %v", err)
	}
	if second != EnsureUnchanged {
		t.Fatalf("未归一化输入重复调用不应再次重写, outcome=%d", second)
	}
}

func TestEnsureFileDropsObsoleteKeys(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"obsolete_key":true}`+"\n"), 0o600); err != nil {
		t.Fatalf("写入初始文件失败: %v", err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load 返回错误: %v", err)
	}
	if _, err := EnsureFile(path, loaded); err != nil {
		t.Fatalf("EnsureFile 返回错误: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if bytes.Contains(data, []byte("obsolete_key")) {
		t.Fatalf("废弃键应被移除:\n%s", data)
	}
}

func TestLoadReportsBrokenFileInsteadOfUsingBackup(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, content string
		want          []string
	}{
		{"多余逗号", "{\n  \"priority\": [\"New Game\",]\n}", []string{"第 2 行第 27 列"}},
		{"类型错误", "{\n  \"log\": {\n    \"max_backups\": \"3\"\n  }\n}", []string{"第 3 行第 22 列", "log.max_backups", "string", "int"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "settings.json")
			content, backup := []byte(tc.content), []byte(`{"priority":["Old Game"]}`)
			writeFiles(t, map[string][]byte{path: content, path + ".bak": backup})

			_, err := Load(path)
			if err == nil {
				t.Fatal("配置写错时应返回错误，不应改用备份")
			}
			for _, want := range append(tc.want, strconv.Quote(path), strconv.Quote(path+".bak")) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("错误应包含 %q: %v", want, err)
				}
			}
			assertContent(t, path, content)
			assertContent(t, path+".bak", backup)
		})
	}
}

func TestLoadOmitsBackupHintWithoutBackup(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	writeFiles(t, map[string][]byte{path: []byte("{")})
	if _, err := Load(path); err == nil || strings.Contains(err.Error(), ".bak") {
		t.Fatalf("没有备份时不应提到备份: %v", err)
	}
}

func TestMissingFileIsCreatedWithDefaultsBesideBackup(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")
	backup := []byte(`{"priority":["Old Game"]}`)
	writeFiles(t, map[string][]byte{path + ".bak": backup})

	loaded, err := Load(path)
	if err != nil || !reflect.DeepEqual(loaded, DefaultSettings()) {
		t.Fatalf("主文件缺失时应使用默认值, settings=%#v err=%v", loaded, err)
	}
	outcome, err := EnsureFile(path, loaded)
	if err != nil || outcome != EnsureCreated {
		t.Fatalf("主文件缺失时应创建, outcome=%d err=%v", outcome, err)
	}
	assertContent(t, path+".bak", backup)
}

func TestEnsureFileKeepsZeroWatchStallMinutes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "settings.json")
	settings := DefaultSettings()
	settings.WatchStallMinutes = 0
	if _, err := EnsureFile(path, settings); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(path)
	if err != nil || loaded.WatchStallMinutes != 0 {
		t.Fatalf("写 0 应保留，表示关闭: %d, err=%v", loaded.WatchStallMinutes, err)
	}
}

func writeFiles(t *testing.T, files map[string][]byte) {
	t.Helper()
	for path, content := range files {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func assertContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("文件应保留: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s 内容应保持不变:\n实际=%q\n期望=%q", path, got, want)
	}
}
