package logging

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"
)

func TestLockedActiveLogKeepsBackupsUntilReleased(t *testing.T) {
	stderr := captureStderr(t)
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "miner.log")
		writeLogFiles(t, path, map[string]string{".1": "one", ".2": "two", ".3": "three"})
		rf := openRotatingFile(t, path, 3, 3)
		writeLogRecord(t, rf, "r00")
		release := openShared(t, path, shareWithoutDelete)
		for _, record := range []string{"r01", "r02", "r03"} {
			writeLogRecord(t, rf, record)
		}
		time.Sleep(rotationRetryInterval)
		writeLogRecord(t, rf, "r04")
		assertLogFiles(t, path, map[string]string{"": "r00r01r02r03r04", ".1": "one", ".2": "two", ".3": "three"})
		assertWarningCount(t, stderr, 2)

		release()
		time.Sleep(rotationRetryInterval)
		writeLogRecord(t, rf, "r05")
		assertLogFiles(t, path, map[string]string{"": "r05", ".1": "r00r01r02r03r04", ".2": "one", ".3": "two"})
	})
}

func TestLockedBackupLosesNothingBeyondOldest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "miner.log")
		writeLogFiles(t, path, map[string]string{".1": "one", ".2": "two", ".3": "three"})
		rf := openRotatingFile(t, path, 3, 3)
		release := openShared(t, path+".1", shareWithoutDelete)
		for _, record := range []string{"r00", "r01", "r02", "r03"} {
			writeLogRecord(t, rf, record)
			time.Sleep(rotationRetryInterval)
		}
		assertLogFiles(t, path, map[string]string{"": "r01r02r03", ".0": "r00", ".1": "one", ".3": "two"})

		release()
		writeLogRecord(t, rf, "r04")
		assertLogFiles(t, path, map[string]string{"": "r04", ".1": "r01r02r03", ".2": "r00", ".3": "one"})
	})
}

func TestRotationDropsOldestBackupWhileBeingRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "miner.log")
	writeLogFiles(t, path, map[string]string{"": "current", ".1": "one", ".2": "two"})
	openShared(t, path+".2", shareWithoutDelete|windows.FILE_SHARE_DELETE)
	if err := rotateBackups(path, 2); err != nil {
		t.Fatal(err)
	}
	assertLogFiles(t, path, map[string]string{".1": "current", ".2": "one"})
}

func TestStartupWithLockedActiveLogKeepsBackups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "miner.log")
	contents := map[string]string{"": "current", ".1": "one", ".2": "two", ".3": "three"}
	writeLogFiles(t, path, contents)
	openShared(t, path, shareWithoutDelete)
	for range 2 {
		if _, err := newRotatingFile(path, 3, 3); err == nil {
			t.Fatal("活动文件无法轮转时应返回错误")
		}
	}
	assertLogFiles(t, path, contents)
}
