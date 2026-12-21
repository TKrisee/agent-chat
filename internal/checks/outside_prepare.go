package checks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type outsideHydration struct {
	env     []string
	cleanup func(*Result, *error)
}

// Only the fixed, existing sandboxed recipes can hydrate the frozen host
// checkout. Nothing from a worker's mutable dependency directories is copied.
func (e *Executor) prepareOutsideDependencies(ctx context.Context, repo repositoryPaths, req Request) (outsideHydration, error) {
	var chain Toolchain
	switch req.OutsidePrepare {
	case "npm-ci":
		chain = ToolchainNode
	case "go-mod-download":
		chain = ToolchainGo
	default:
		return outsideHydration{}, errors.New("outside check has an unsupported dependency preparation recipe")
	}
	t, err := e.verifiedTool(ctx, chain)
	if err != nil {
		return outsideHydration{}, fmt.Errorf("%w: %w", ErrDependencyPreparation, err)
	}
	if chain == ToolchainNode {
		if _, err := os.Lstat(filepath.Join(repo.work, "node_modules")); !errors.Is(err, os.ErrNotExist) {
			return outsideHydration{}, fmt.Errorf("%w: checkout already has node_modules; omit the warm copy when the check uses npm-ci", ErrDependencyPreparation)
		}
		if _, err := e.host(ctx, e.config.Git, "-C", repo.work, "check-ignore", "--quiet", "--", "node_modules/"); err != nil {
			return outsideHydration{}, fmt.Errorf("%w: ignore node_modules in the project before running the prepared outside check", ErrDependencyPreparation)
		}
	}
	stage, err := os.MkdirTemp(repo.work, ".agentchat-prepare-")
	if err != nil {
		return outsideHydration{}, err
	}
	result := outsideHydration{}
	var modules string
	var owned os.FileInfo
	result.cleanup = func(check *Result, runErr *error) {
		if owned != nil {
			cleanupCheckDirectory(modules, owned, check, runErr)
		}
		if err := removePreparation(stage); err != nil {
			check.Passed = false
			*runErr = errors.Join(*runErr, fmt.Errorf("remove private preparation stage: %w", err))
		}
	}
	prepared, err := e.prepareStage(ctx, repo, t, PrepareRequest{Worktree: repo.work, Recipe: req.OutsidePrepare, Timeout: req.Timeout, CompositeReadRoots: req.CompositeReadRoots}, stage)
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrDependencyPreparation, err)
	}
	if !prepared.Passed {
		note := strings.TrimSpace(prepared.Stderr)
		if len(note) > 512 {
			note = note[len(note)-512:]
		}
		return result, fmt.Errorf("%w: %s failed: %s", ErrDependencyPreparation, req.OutsidePrepare, note)
	}
	if chain == ToolchainGo {
		result.env = []string{"GOMODCACHE=" + filepath.Join(stage, "modules")}
		return result, nil
	}
	from := filepath.Join(stage, "node_modules")
	info, err := os.Lstat(from)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if !info.IsDir() {
		return result, fmt.Errorf("%w: prepared node_modules is not a directory", ErrDependencyPreparation)
	}
	modules = filepath.Join(repo.work, "node_modules")
	if _, err := os.Lstat(modules); !errors.Is(err, os.ErrNotExist) {
		return result, fmt.Errorf("%w: dependency destination changed during preparation", ErrDependencyPreparation)
	}
	if err := os.Rename(from, modules); err != nil {
		return result, err
	}
	owned = info
	return result, nil
}
