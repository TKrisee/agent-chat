package platform

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// loginItem is the system's own start-at-login entry: a launchd agent on
// macOS, an XDG autostart entry on Linux, a Run key value on Windows.
type loginItem interface {
	IsEnabled() bool
	Enable() error
	Disable() error
}

// errTemporary refuses a login entry for a test or preview build: the system
// clears its temporary folders, so the entry would start a missing app.
var errTemporary = errors.New("the app or its data is in a temporary folder")

// temporaryFolders are where test runs and previews put their builds and data.
var temporaryFolders = func() []string { return []string{os.TempDir(), "/tmp"} }

func temporary(path string) bool {
	for _, root := range temporaryFolders() {
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		if Inside(root, path) {
			return true
		}
	}
	return false
}

// loginPathName is the file with the PATH the app had at its last start. A
// login session may give it a shorter one that lacks the provider CLIs. On
// Windows it gets the whole one, also with what was installed since.
const loginPathName = ".login-path"

// UseLoginPath gives the app started at login the PATH of its last start.
func UseLoginPath(dataDirectory string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	path, err := os.ReadFile(filepath.Join(dataDirectory, loginPathName))
	if err != nil {
		return err
	}
	return os.Setenv("PATH", string(path))
}

// login names one entry per data folder, so two installations don't share
// it.
func (c Config) login() (loginItem, error) {
	executable, err := filepath.EvalSymlinks(c.Executable)
	if err != nil {
		return nil, err
	}
	data, err := filepath.EvalSymlinks(c.DataDirectory)
	if err != nil {
		return nil, err
	}
	if temporary(executable) || temporary(data) {
		return nil, errTemporary
	}
	hash := sha256.Sum256([]byte(data))
	return newLoginItem(fmt.Sprintf("com.agentchat.local.%x", hash[:8]), []string{executable, "--data-dir", data, "--login-launch",
		fmt.Sprintf("--enable-agent-runs=%t", c.AgentRuns)}), nil
}

// setLogin applies the preference and returns the system's refusal. A build
// in a temporary folder is left alone.
func setLogin(config Config, enabled bool) error {
	item, err := config.login()
	if errors.Is(err, errTemporary) {
		return nil
	}
	if err != nil {
		return err
	}
	if enabled {
		if err := os.WriteFile(filepath.Join(config.DataDirectory, loginPathName), []byte(os.Getenv("PATH")), 0o600); err != nil {
			return err
		}
		return item.Enable()
	}
	if item.IsEnabled() {
		return item.Disable()
	}
	return nil
}
