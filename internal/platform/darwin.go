package platform

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func diskBytes(path string) (uint64, uint64, error) {
	var stats syscall.Statfs_t
	if err := syscall.Statfs(path, &stats); err != nil {
		return 0, 0, err
	}
	return stats.Blocks * uint64(stats.Bsize), stats.Bavail * uint64(stats.Bsize), nil
}

type loginAgent struct {
	label, path, domain string
	contents            []byte
}

func prepareLogin(config Config) (loginAgent, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return loginAgent{}, err
	}
	executable, err := filepath.EvalSymlinks(config.Executable)
	if err != nil {
		return loginAgent{}, err
	}
	data, err := filepath.EvalSymlinks(config.DataDirectory)
	if err != nil {
		return loginAgent{}, err
	}
	for _, path := range []string{executable, data} {
		if !filepath.IsAbs(path) || strings.HasPrefix(path, "/private/tmp/") || strings.HasPrefix(path, "/private/var/folders/") {
			return loginAgent{}, errors.New("login requires a stable installation and data path")
		}
	}
	if !filepath.IsAbs(home) {
		return loginAgent{}, errors.New("invalid login home")
	}
	hash := sha256.Sum256([]byte(data))
	label := fmt.Sprintf("com.agentchat.local.%x", hash[:8])
	path := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	quote := func(value string) string {
		var out bytes.Buffer
		_ = xml.EscapeText(&out, []byte(value))
		return out.String()
	}
	var plist strings.Builder
	plist.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>`)
	fmt.Fprintf(&plist, "<key>Label</key><string>%s</string><key>RunAtLoad</key><true/><key>ProgramArguments</key><array>", label)
	for _, arg := range []string{executable, "--data-dir", data, "--enable-agent-runs", "--manage-login-item", "--login-launch"} {
		fmt.Fprintf(&plist, "<string>%s</string>", quote(arg))
	}
	fmt.Fprintf(&plist, "</array><key>WorkingDirectory</key><string>%s</string>", quote(data))
	// Preserve the operator's binary lookup path without copying token or
	// credential environment variables into the login service.
	fmt.Fprintf(&plist, "<key>EnvironmentVariables</key><dict><key>PATH</key><string>%s</string></dict>", quote(os.Getenv("PATH")))
	plist.WriteString("<key>StandardOutPath</key><string>/dev/null</string><key>StandardErrorPath</key><string>/dev/null</string></dict></plist>")
	return loginAgent{label: label, path: path, domain: "gui/" + strconv.Itoa(os.Getuid()), contents: []byte(plist.String())}, nil
}

func launchctl(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "/bin/launchctl", args...).Run()
}

func (a loginAgent) loaded(ctx context.Context) bool {
	return launchctl(ctx, "print", a.domain+"/"+a.label) == nil
}

func (a loginAgent) owned() (bool, error) {
	info, err := os.Lstat(a.path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Getuid()) || !info.Mode().IsRegular() || info.Size() > 16<<10 {
		return false, errors.New("login item path is not a trusted file")
	}
	blob, err := os.ReadFile(a.path)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(blob, a.contents) {
		return false, errors.New("login item differs from this installation")
	}
	return true, nil
}

func inspectLogin(ctx context.Context, config Config) (string, string) {
	agent, err := prepareLogin(config)
	if err != nil {
		return "unavailable", "Login requires a stable app installation outside temporary directories."
	}
	owned, err := agent.owned()
	if err != nil {
		return "unavailable", "Another login registration occupies this installation’s item."
	}
	if !owned {
		return "inactive", "No login item has been installed by this app."
	}
	if agent.loaded(ctx) {
		return "registered", "The app’s login service is registered with macOS."
	}
	return "pending", "The login item exists but macOS has not loaded it."
}

func setLogin(ctx context.Context, config Config, enabled bool) (string, string) {
	agent, err := prepareLogin(config)
	if err != nil {
		return "unavailable", "Login requires a stable app installation outside temporary directories."
	}
	owned, err := agent.owned()
	if err != nil {
		return "unavailable", "Another login registration occupies this installation’s item."
	}
	if !enabled {
		if !owned {
			return "inactive", "No login item is registered by this app."
		}
		if agent.loaded(ctx) && launchctl(ctx, "bootout", agent.domain+"/"+agent.label) != nil {
			return "unavailable", "macOS did not unload the app’s login service."
		}
		if os.Remove(agent.path) != nil {
			return "unavailable", "The app could not remove its login item."
		}
		return "inactive", "The app’s login item has been removed."
	}
	if !owned {
		dir := filepath.Dir(agent.path)
		if os.MkdirAll(dir, 0700) != nil {
			return "unavailable", "The app could not create the login item directory."
		}
		canonical, err := filepath.EvalSymlinks(dir)
		if err != nil || canonical != dir {
			return "unavailable", "The login item directory is redirected."
		}
		file, err := os.OpenFile(agent.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return "unavailable", "The app could not create its login item."
		}
		_, err = file.Write(agent.contents)
		err = errors.Join(err, file.Close())
		if err != nil {
			_ = os.Remove(agent.path)
			return "unavailable", "The app could not write its login item."
		}
	}
	if !agent.loaded(ctx) {
		_ = launchctl(ctx, "bootstrap", agent.domain, agent.path)
	}
	if agent.loaded(ctx) {
		return "registered", "The app’s login service is registered with macOS."
	}
	return "pending", "The login item exists but macOS has not loaded it. Review Login Items in System Settings."
}
