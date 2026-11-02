//go:build !windows

package storage

import (
	"errors"
	"os"
)

func syncDir(directory string) error {
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	syncErr := syncDirectoryFile(dir)
	return errors.Join(syncErr, dir.Close())
}
