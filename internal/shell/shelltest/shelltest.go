// Package shelltest makes stand-in programs out of shell scripts. For tests
// only.
package shelltest

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"

	"github.com/TKrisee/slop-machine/internal/shell"
)

// Program writes a script as the program at path and returns where it is:
// with .exe behind it on Windows, where nothing else starts like a program.
func Program(path, script string) (string, error) {
	if runtime.GOOS != "windows" {
		return path, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700)
	}
	self, err := os.Executable()
	return path + ".exe", errors.Join(err, os.WriteFile(path+".sh", []byte(script), 0o600), os.Link(self, path+".exe"))
}

// There the program is this test binary, which runs the script beside it.
func init() {
	script := strings.TrimSuffix(os.Args[0], ".exe") + ".sh"
	if _, err := os.Stat(script); err != nil || runtime.GOOS != "windows" {
		return
	}
	argv, err := shell.Argv("")
	if err != nil {
		os.Exit(127)
	}
	cmd := exec.Command(argv[0], append([]string{argv[1], script}, os.Args[1:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	_ = cmd.Run()
	os.Exit(cmd.ProcessState.ExitCode())
}

// Running reports whether a process is still there.
func Running(pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	defer process.Release()
	return runtime.GOOS == "windows" || process.Signal(syscall.Signal(0)) == nil
}
