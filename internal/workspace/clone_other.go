//go:build !darwin && !linux

package workspace

import (
	"errors"
	"os"
)

func cloneFileOnDisk(_, _ *os.File, _ string) error { return errors.ErrUnsupported }
