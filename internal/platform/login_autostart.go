//go:build !windows && !darwin

package platform

import "github.com/emersion/go-autostart"

func newLoginItem(name string, argv []string) loginItem {
	return &autostart.App{Name: name, DisplayName: "Slop Machine", Exec: argv}
}
