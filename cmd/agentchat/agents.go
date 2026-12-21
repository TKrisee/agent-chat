package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/TKrisee/agent-chat/contract/schemas"
	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/platform"
	"github.com/TKrisee/agent-chat/internal/project"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
	"github.com/TKrisee/agent-chat/prompts"
	"github.com/TKrisee/agent-chat/seed"
)

type agentRuns struct {
	engine            *project.Engine
	providerResources runner.Runner
	runtime           *providerRuntime
	workspaces        *workspace.Manager
}

type agentRunResources struct {
	runner.Runner
	workspaces *workspace.Manager
}

func (r agentRunResources) Close() error {
	return errors.Join(r.Runner.Close(), r.workspaces.Close())
}

type mcpBinding struct {
	proxy *mcpproxy.Proxy
	url   string
}

func openAgentRuns(ctx context.Context, dataDirectory string, database *store.Store, platformRuntime *platform.Runtime, library *skills.Manager, bindings ...mcpBinding) (*agentRuns, error) {
	projects := filepath.Join(dataDirectory, "projects")
	contextDirectory := filepath.Join(dataDirectory, "context")
	for _, directory := range []string{projects, contextDirectory} {
		canonical, err := privateDataDirectory(directory)
		if err != nil {
			return nil, err
		}
		if canonical != directory {
			return nil, fmt.Errorf("app-owned directory must not be a symlink: %s", directory)
		}
	}
	providers := discoverProviders(ctx, dataDirectory, database)
	startup := &agentRuns{runtime: providers}
	keepProviders := false
	defer func() {
		if !keepProviders {
			_ = providers.close()
		}
	}()
	router := providers.router()
	if len(router.Providers) == 0 {
		return startup, errors.New("no installed provider passed its local startup probe")
	}
	executor, err := checks.New(checks.Config{DataDir: filepath.Join(dataDirectory, "checks")})
	if err != nil {
		return startup, err
	}
	for _, toolchain := range []checks.Toolchain{checks.ToolchainGo, checks.ToolchainNode} {
		if err := executor.Probe(ctx, toolchain); err != nil {
			return startup, fmt.Errorf("check sandbox preflight for %s: %w", toolchain, err)
		}
	}
	workspaces, err := workspace.New(filepath.Join(dataDirectory, "worktrees"))
	if err != nil {
		return startup, err
	}
	keepWorkspaces := false
	defer func() {
		if !keepWorkspaces {
			_ = workspaces.Close()
		}
	}()
	skills, err := materializeSkills(dataDirectory)
	if err != nil {
		return startup, fmt.Errorf("prepare app skills: %w", err)
	}
	snapshot, err := database.Snapshot(ctx, store.OperatorID)
	if err != nil {
		return startup, err
	}
	var binding mcpBinding
	if len(bindings) > 0 {
		binding = bindings[0]
	}
	engine, err := project.New(project.Config{
		MCPProxy: binding.proxy, MCPProxyURL: binding.url,
		Store: database, Runner: router, Checks: executor, Workspaces: workspaces,
		ProjectsDir: projects, ContextDir: contextDirectory, Schemas: schemas.Files, Prompts: prompts.Files,
		WorkerLimit: snapshot.Settings.WorkerLimit, SkillPaths: skills, CostPolicy: providers.costPolicy, CostCatalog: providers.costCatalog,
		WorkActivity: platformRuntime.WorkActivity, Skills: library,
		AdmitWork: func(path string) error {
			settings, err := database.Settings(ctx, store.OperatorID)
			if err != nil {
				return err
			}
			return platformRuntime.AdmitWork(path, settings.FreeFloorGB)
		},
	})
	if err != nil {
		return startup, err
	}
	keepProviders = true
	keepWorkspaces = true
	return &agentRuns{engine: engine, runtime: providers, providerResources: agentRunResources{Runner: router, workspaces: workspaces}, workspaces: workspaces}, nil
}

func materializeSkills(dataDirectory string) ([]string, error) {
	var files []string
	digest := sha256.New()
	err := fs.WalkDir(seed.Files, "skills", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := seed.Files.ReadFile(name)
		if err != nil {
			return err
		}
		files = append(files, name)
		fmt.Fprintf(digest, "%s:%d:", name, len(content))
		_, _ = digest.Write(content)
		return nil
	})
	if err != nil {
		return nil, err
	}
	parent, err := privateDataDirectory(filepath.Join(dataDirectory, "seed"))
	if err != nil {
		return nil, err
	}
	if parent != filepath.Join(dataDirectory, "seed") {
		return nil, fmt.Errorf("app-owned seed directory must not be a symlink: %s", parent)
	}
	target := filepath.Join(parent, hex.EncodeToString(digest.Sum(nil)))
	if _, err := os.Lstat(target); os.IsNotExist(err) {
		stage, err := os.MkdirTemp(parent, ".seed-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(stage)
		for _, name := range files {
			local := filepath.Join(stage, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
				return nil, err
			}
			content, err := seed.Files.ReadFile(name)
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(local, content, 0600); err != nil {
				return nil, err
			}
		}
		if err := os.Rename(stage, target); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	// A damaged or redirected seed fails closed. Never load instructions from
	// outside the embedded copy when starting an unattended provider.
	for _, name := range files {
		local := filepath.Join(target, filepath.FromSlash(name))
		if actual, err := filepath.EvalSymlinks(local); err != nil || actual != local {
			return nil, fmt.Errorf("invalid seeded skill path: %s", name)
		}
		expected, err := seed.Files.ReadFile(name)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(local)
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(expected)) {
			return nil, fmt.Errorf("seeded skill differs from embedded copy: %s", name)
		}
		actual, err := os.ReadFile(local)
		if err != nil || !bytes.Equal(actual, expected) {
			return nil, fmt.Errorf("seeded skill differs from embedded copy: %s", name)
		}
	}

	chosen := []string{
		"in-your-own-words", "sharpen", "reframe", "principle-sequence-verifiable-units",
		"principle-prove-it-works", "milestones", "check-commands", "review", "report",
	}
	skills := make([]string, 0, len(chosen))
	for _, name := range chosen {
		skills = append(skills, filepath.Join(target, "skills", name, "SKILL.md"))
	}
	return skills, nil
}
