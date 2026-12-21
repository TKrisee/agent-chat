//go:build !darwin

package workspace

import (
	"context"
	"io/fs"
	"os"
)

func copyWarmFile(ctx context.Context, in *os.File, dest *os.Root, path string, mode fs.FileMode) error {
	return copyWarmBytes(ctx, in, dest, path, mode)
}
