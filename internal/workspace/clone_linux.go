package workspace

import (
	"os"

	"golang.org/x/sys/unix"
)

func cloneFileOnDisk(from, destDir *os.File, name string) error {
	fd, err := unix.Openat(int(destDir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.IoctlFileClone(fd, int(from.Fd())); err != nil {
		_ = unix.Unlinkat(int(destDir.Fd()), name, 0)
		return err
	}
	return nil
}
