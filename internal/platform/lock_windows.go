package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// ErrLocked reports that another process holds the file lock.
var ErrLocked = errors.New("file is locked by another process")

// LockFile takes an exclusive lock on file without waiting. Closing the file
// releases it.
func LockFile(file *os.File) error {
	err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrLocked
	}
	return err
}
