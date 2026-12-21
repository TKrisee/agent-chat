package runner

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func validateWorkerWorkspace(opts *SessionOptions) (string, error) {
	if !opts.UseHomeFolder && len(opts.WarmReadRoots) == 0 {
		return "", nil
	}
	if opts.Role != "worker" || opts.NoTools || opts.WritableRoot == "" {
		return "", errors.New("worker workspace access requires a scoped writable worker")
	}
	for _, path := range opts.WarmReadRoots {
		real, err := ownedDirectory(path)
		if err != nil || real != path || pathContains(real, opts.WritableRoot) || pathContains(opts.WritableRoot, real) ||
			strings.ContainsAny(path, "*?[]()\\\n\r") {
			return "", errors.New("warm folder must be a canonical directory outside the writable worker checkout")
		}
	}
	if !opts.UseHomeFolder {
		return "", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("operator home is unavailable")
	}
	home, err = ownedDirectory(home)
	if err != nil || home == string(filepath.Separator) || pathContains(opts.WritableRoot, home) {
		return "", errors.New("operator home overlaps the writable checkout")
	}
	return filepath.Clean(home), nil
}

// WarmLinksVerified reports whether all available worker adapters have a
// verified read-only policy for a physical link target outside the worktree.
func (r *Router) WarmLinksVerified() bool {
	if len(r.Providers) == 0 {
		return false
	}
	for _, adapter := range r.Providers {
		check, ok := adapter.(interface{ WarmLinksVerified() bool })
		if !ok || !check.WarmLinksVerified() {
			return false
		}
	}
	return true
}

func (c *Codex) WarmLinksVerified() bool {
	return runtime.GOOS == "darwin" && c.Available()
}

func (c *Claude) WarmLinksVerified() bool {
	return runtime.GOOS == "darwin" && c.Available() && c.WritesVerified() &&
		claudeVersionAtLeast(c.version, [3]int{2, 1, 353})
}

func validateCompositeReadRoots(opts SessionOptions) error {
	if len(opts.CompositeReadRoots) == 0 {
		return nil
	}
	if opts.NoTools || runtime.GOOS != "darwin" {
		return errors.New("composite read roots require the verified macOS provider sandbox")
	}
	for _, path := range opts.CompositeReadRoots {
		real, err := ownedDirectory(path)
		if err != nil || real != path || pathContains(real, opts.CWD) || pathContains(opts.CWD, real) ||
			strings.ContainsAny(path, "*?[]()\\\n\r") {
			return errors.New("composite read root must be a canonical sibling checkout")
		}
	}
	return nil
}
