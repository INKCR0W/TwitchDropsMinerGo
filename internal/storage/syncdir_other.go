//go:build !windows && !linux && !darwin

package storage

import "os"

func syncDirectoryFile(dir *os.File) error {
	return dir.Sync()
}
