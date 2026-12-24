//go:build !windows

package platform

import (
	"os"
	"os/exec"
	"strconv"
)

// holdAwake runs the system's own sleep blocker: caffeinate on macOS,
// systemd-inhibit elsewhere. Both also end when the app's process does.
func holdAwake() (*awakeHold, error) {
	argv := awakeCommand(strconv.Itoa(os.Getpid()))
	cmd := exec.Command(argv[0], argv[1:]...)
	group := NewGroup(cmd)
	if err := group.Start(); err != nil {
		return nil, err
	}
	hold := &awakeHold{done: make(chan struct{}), stop: func() { _ = group.End() }}
	go func() {
		_ = cmd.Wait()
		close(hold.done)
	}()
	return hold, nil
}
