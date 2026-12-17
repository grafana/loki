//go:build unix

package chunkbuilder

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// lockDirectory takes an exclusive lock on dir, which it creates, so that no
// other chunk-builder uses it at the same time, and returns what releases it.
// The lock is a flock of a file in dir, which the kernel releases when the
// process ends, so a crash never leaves it held.
func lockDirectory(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("failed to create the checkpoint directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, dirLockName), os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, fmt.Errorf("failed to open the lock of the checkpoint directory: %w", err)
	}
	fd := int(f.Fd())
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("another chunk-builder uses the checkpoint directory %s", dir)
		}
		return nil, fmt.Errorf("failed to lock the checkpoint directory: %w", err)
	}
	return func() {
		_ = unix.Flock(fd, unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
