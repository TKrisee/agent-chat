package platform

import (
	"errors"
	"strings"
	"syscall"

	"golang.org/x/sys/windows/registry"
)

// runKey is a value under the current user's Run key, the entry Windows
// starts at login. (go-autostart's Windows shortcut needs cgo and COM.)
type runKey struct {
	name    string
	command string
}

const runPath = `Software\Microsoft\Windows\CurrentVersion\Run`

func newLoginItem(name string, argv []string) loginItem {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = syscall.EscapeArg(arg)
	}
	return runKey{name: name, command: strings.Join(quoted, " ")}
}

func (k runKey) IsEnabled() bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, runPath, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	_, _, err = key.GetStringValue(k.name)
	return err == nil
}

func (k runKey) Enable() error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, runPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.SetStringValue(k.name, k.command)
}

func (k runKey) Disable() error {
	key, err := registry.OpenKey(registry.CURRENT_USER, runPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	if err := key.DeleteValue(k.name); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}
