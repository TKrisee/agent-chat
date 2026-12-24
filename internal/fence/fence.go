// Package fence limits where a command, and everything it starts, can write.
// The operating system enforces it: Seatbelt on macOS, Landlock on Linux and
// a low integrity level on Windows. Reads, the network, other programs and
// system services stay as they are.
package fence

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Folder is the real path of a folder a run may write, by which the system
// judges. The folder itself must not be a link: an earlier run could have put
// one in its place.
func Folder(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is no longer a folder", path)
	}
	return filepath.EvalSymlinks(path)
}

// Apply changes cmd so that it can write only in the writable folders and
// the computer's shared /tmp, where it can't remove or move what was there
// before. It returns an error when this computer can't enforce that; the
// caller must then not run cmd.
func Apply(cmd *exec.Cmd, writable ...string) error {
	if cmd.Err != nil {
		return cmd.Err
	}
	roots := make([]string, len(writable))
	for i, dir := range writable {
		real, err := Folder(dir)
		if err != nil {
			return err
		}
		if real == filepath.Dir(real) {
			return errors.New("a whole disk can't be a writable folder")
		}
		roots[i] = real
	}
	if err := apply(cmd, roots); err != nil {
		return fmt.Errorf("this computer can't limit where commands write: %w", err)
	}
	return nil
}
