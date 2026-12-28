package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestLoadUserFileLocatesErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, content, want string }{
		{"多余逗号", "{\n  \"name\": \"a\",\n}", "第 3 行第 1 列"},
		{"中文之后按字符计列", `{"name": "中文"，"count": 1}`, "第 1 行第 14 列"},
		{"换行符为 CRLF", "{\r\n  \"count\": x\r\n}", "第 2 行第 12 列"},
		{"缺少右括号", "{\n  \"count\": 1\n\n", "第 2 行第 12 列"},
		{"空文件", "", "第 1 行第 1 列"},
		{"类型错误", "{\n  \"count\": \"1\"\n}", "第 2 行第 14 列"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "user.json")
			writeUserFiles(t, map[string]string{path: tc.content})

			actual, err := LoadUserFile(path, sampleState{Name: "default"})
			if actual != (sampleState{}) || err == nil {
				t.Fatalf("解析失败应返回错误和零值, got=%#v err=%v", actual, err)
			}
			for _, want := range []string{strconv.Quote(path), tc.want + ": "} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("错误应包含 %q: %v", want, err)
				}
			}
			var syntaxErr *json.SyntaxError
			var typeErr *json.UnmarshalTypeError
			if !errors.As(err, &syntaxErr) && !errors.As(err, &typeErr) {
				t.Errorf("应保留原始解析错误: %v", err)
			}
		})
	}
}

func TestLoadUserFileReportsReadFailure(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	actual, err := LoadUserFile(path, sampleState{Name: "default"})
	var readErr *os.PathError
	if actual != (sampleState{}) || !errors.As(err, &readErr) || readErr.Path != path {
		t.Fatalf("读不到文件时应返回错误而不是默认值, got=%#v err=%v", actual, err)
	}
}

func TestSaveUserFileReplacesOnlyTheFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "user.json")
	writeUserFiles(t, map[string]string{path: "{}", path + ".bak": "backup"})

	expected := sampleState{Name: "saved", Count: 2}
	if err := SaveUserFile(path, expected); err != nil {
		t.Fatal(err)
	}
	if actual, err := LoadUserFile(path, sampleState{}); err != nil || actual != expected {
		t.Errorf("应写入新内容, got=%#v err=%v", actual, err)
	}
	assertUserFiles(t, filepath.Dir(path), "user.json", "user.json.bak")
	assertUserContent(t, path+".bak", "backup")
}

func TestSaveUserFileFailureLeavesFilesIntact(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "user.json")
	// 非空目录占住目标路径，使改名在各平台都失败
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(path, "blocker")
	writeUserFiles(t, map[string]string{blocker: "keep", path + ".bak": "backup"})

	err := SaveUserFile(path, sampleState{})
	var renameErr *os.LinkError
	if !errors.As(err, &renameErr) || renameErr.New != path {
		t.Fatalf("应返回替换错误, got=%v", err)
	}
	assertUserFiles(t, filepath.Dir(path), "user.json", "user.json.bak")
	assertUserContent(t, blocker, "keep")
	assertUserContent(t, path+".bak", "backup")
}

func writeUserFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func assertUserContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Errorf("%s 应保持不变, got=%q err=%v", path, got, err)
	}
}

func assertUserFiles(t *testing.T, directory string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, want) {
		t.Errorf("目录内文件不匹配, got=%q want=%q", names, want)
	}
}
