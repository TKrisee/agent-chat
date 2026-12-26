package platform

import (
	"os"
	"os/exec"
	"path/filepath"

	"github.com/emersion/go-autostart"
)

// macLogin names the Mac app the entry belongs to, so the system's list of
// background items shows the app's name and icon.
type macLogin struct{ autostart.App }

func newLoginItem(name string, argv []string) loginItem {
	return &macLogin{autostart.App{Name: name, Exec: argv}}
}

func (l *macLogin) Enable() error {
	if err := l.App.Enable(); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	return exec.Command("/usr/bin/plutil", "-insert", "AssociatedBundleIdentifiers", "-string", "io.github.tkrisee.slop-machine",
		filepath.Join(home, "Library", "LaunchAgents", l.Name+".plist")).Run()
}
