package runner

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/TKrisee/slop-machine/internal/platform"
)

// normalize checks what every provider requires of a session and makes its
// folders canonical. It returns the operator home a worker may use, if any.
func (opts *SessionOptions) normalize() (string, error) {
	if err := opts.validateMCPProxy(); err != nil {
		return "", err
	}
	cwd, err := ownedDirectory(opts.CWD)
	if err != nil {
		return "", err
	}
	opts.CWD = cwd
	if opts.WritableRoot != "" {
		root, err := ownedDirectory(opts.WritableRoot)
		if err != nil {
			return "", err
		}
		// A CLI that may write can always write its cwd. Requiring equality
		// keeps the whole command scope inside the one granted root.
		if root != cwd || root == string(filepath.Separator) {
			return "", errors.New("writable root must be the owned working directory")
		}
		opts.WritableRoot = root
	}
	if err := validateCompositeReadRoots(*opts); err != nil {
		return "", err
	}
	return validateWorkerWorkspace(opts)
}

func validateWorkerWorkspace(opts *SessionOptions) (string, error) {
	if opts.AllowOutsideWorkerCommands && (!opts.workerNetworkEnabled() || opts.ProjectID == "" || opts.ReplyOnly) {
		return "", errors.New("commands outside the sandbox need a project worker")
	}
	if !opts.UseHomeFolder {
		return "", nil
	}
	if opts.Role != "worker" || opts.WritableRoot == "" {
		return "", errors.New("worker workspace access requires a scoped writable worker")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("operator home is unavailable")
	}
	home, err = ownedDirectory(home)
	if err != nil || home == string(filepath.Separator) || platform.Inside(opts.WritableRoot, home) {
		return "", errors.New("operator home overlaps the writable checkout")
	}
	return filepath.Clean(home), nil
}

func validateCompositeReadRoots(opts SessionOptions) error {
	// Every OS keeps siblings read-only through the CLI's own scoping: Codex
	// workspaceWrite writes only its writable roots, and Claude gets them as
	// --add-dir with Edit deny rules and sandbox denyWrite.
	for _, path := range opts.CompositeReadRoots {
		real, err := ownedDirectory(path)
		if err != nil || real != path || platform.Inside(real, opts.CWD) || platform.Inside(opts.CWD, real) {
			return errors.New("composite read root must be a canonical sibling checkout")
		}
	}
	return nil
}
