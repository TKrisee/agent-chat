package workspace

import (
	"os"

	"golang.org/x/sys/unix"
)

func cloneFileOnDisk(from, destDir *os.File, name string) error {
	return unix.Fclonefileat(int(from.Fd()), int(destDir.Fd()), name, unix.CLONE_NOOWNERCOPY)
}
