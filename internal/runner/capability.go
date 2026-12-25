package runner

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// The floors are the first releases with every flag and stream field the
// runner uses.
const (
	MinimumCodexVersion  = "0.177.1"
	MinimumClaudeVersion = "2.1.353"
)

var (
	codexVersion  = regexp.MustCompile(`^codex-cli ([0-9]+\.[0-9]+\.[0-9]+)$`)
	claudeVersion = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+) \(Claude Code\)$`)
)

// ProviderVersionError is a CLI whose version is too old or can't be read.
type ProviderVersionError struct {
	Provider, Minimum, Version string
}

func (e *ProviderVersionError) Error() string {
	if e.Version == "" {
		return fmt.Sprintf("%s version could not be verified. Install %s or newer and restart Slop Machine.", e.Provider, e.Minimum)
	}
	return fmt.Sprintf("%s %s is too old. Update to %s or newer and restart Slop Machine.", e.Provider, e.Version, e.Minimum)
}

// probeCLI fills in config's defaults, finds the CLI and checks the version
// it reports against minimum. It returns the CLI's absolute path, since
// turns may run in another folder, and the reported version.
func probeCLI(ctx context.Context, config *Config, provider, executable string, pattern *regexp.Regexp, minimum string) (string, string, error) {
	if config.Executable == "" {
		config.Executable = executable
	}
	if config.RequestTimeout <= 0 {
		config.RequestTimeout = 15 * time.Second
	}
	if config.StallTimeout <= 0 {
		config.StallTimeout = defaultStallTimeout
	}
	path, err := exec.LookPath(config.Executable)
	if err != nil {
		return "", "", err
	}
	// The path stays a symlink if it is one: the CLIs update themselves by
	// pointing it at the new version.
	if path, err = filepath.Abs(path); err != nil {
		return "", "", err
	}
	probe, cancel := context.WithTimeout(ctx, config.RequestTimeout)
	defer cancel()
	output, err := exec.CommandContext(probe, path, "--version").Output()
	if err != nil {
		return "", "", fmt.Errorf("read %s version: %w", provider, err)
	}
	reported := strings.TrimSpace(string(output))
	parts := pattern.FindStringSubmatch(reported)
	if len(parts) != 2 || semver.Compare("v"+parts[1], "v"+minimum) < 0 {
		version := ""
		if len(parts) == 2 && len(reported) <= 64 {
			version = parts[1]
		}
		return "", "", &ProviderVersionError{provider, minimum, version}
	}
	return path, reported, nil
}
