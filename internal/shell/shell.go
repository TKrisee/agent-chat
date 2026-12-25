// Package shell says how to run a line of POSIX shell on this computer.
// macOS and Linux have sh. On Windows the app is the shell itself: the one
// Git brings can't start inside a sandbox.
package shell

import (
	"os"
	"os/exec"
	"runtime"
)

const internalArg = "--slop-machine-internal-shell"

// Argv is the command that runs line.
func Argv(line string) ([]string, error) {
	if runtime.GOOS == "windows" {
		self, err := os.Executable()
		return []string{self, internalArg, "-c", line}, err
	}
	sh, err := exec.LookPath("sh")
	return []string{sh, "-c", line}, err
}
