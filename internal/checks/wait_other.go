//go:build !darwin

package checks

import (
	"context"
	"errors"
	"os"
	"os/exec"
)

func waitCheck(_ context.Context, cmd *exec.Cmd, _, _ *os.File) waitResult {
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return waitResult{err: errors.New("sandbox supervision requires macOS")}
}
