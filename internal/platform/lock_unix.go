//go:build !windows

package platform

import (
	"errors"
	"os"
	"syscall"
)

// ErrLocked reports that another process holds the file lock.
var ErrLocked = errors.New("file is locked by another process")

// LockFile takes an exclusive lock on file without waiting. Closing the file
// releases it.
func LockFile(file *os.File) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return ErrLocked
	}
	return err
}
