package workspace

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func copyWarmFile(ctx context.Context, in *os.File, dest *os.Root, path string, mode fs.FileMode) error {
	dir, err := dest.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Fclonefileat(int(in.Fd()), int(dir.Fd()), filepath.Base(path), unix.CLONE_NOOWNERCOPY); err != nil {
		return copyWarmBytes(ctx, in, dest, path, mode)
	}
	return dest.Chmod(path, mode)
}
