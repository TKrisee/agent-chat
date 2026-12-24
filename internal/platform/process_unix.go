//go:build !windows

package platform

import (
	"errors"
	"os/exec"
	"syscall"
)

// Group is a command and every process it starts, so that all of them can
// be ended together.
type Group struct{ cmd *exec.Cmd }

// NewGroup puts cmd in a session and group of its own once Start runs it.
func NewGroup(cmd *exec.Cmd) *Group {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return &Group{cmd}
}

func (g *Group) Start() error { return g.cmd.Start() }

// End ends every process of the group, also those the command left running.
func (g *Group) End() error {
	if err := syscall.Kill(-g.cmd.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
