package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/TKrisee/slop-machine/contract/schemas"
	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/checkscratch"
	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/platform"
	"github.com/TKrisee/slop-machine/internal/project"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/skills"
	"github.com/TKrisee/slop-machine/internal/tools"
	"github.com/TKrisee/slop-machine/internal/workspace"
	"github.com/TKrisee/slop-machine/prompts"
)

type agentRuns struct {
	engine     *project.Engine
	router     *runner.Router
	workspaces *workspace.Manager
}

type mcpBinding struct {
	proxy *mcpproxy.Proxy
	url   string
	pulls githubpr.Service
}

// openAgentRuns discovers the providers into the app's provider runtime and
// starts the project engine on them.
func openAgentRuns(ctx context.Context, providers *providerRuntime, platformRuntime *platform.Runtime, library *skills.Library, binding mcpBinding) (*agentRuns, error) {
	dataDirectory, database := providers.data, providers.database
	projects := filepath.Join(dataDirectory, "projects")
	contextDirectory := filepath.Join(dataDirectory, "context")
	for _, directory := range []string{projects, contextDirectory} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return nil, err
		}
	}
	// The TMPDIRs of checks and agent turns that a crash left go now.
	temp, err := checkscratch.Owner(dataDirectory)
	if err != nil {
		return nil, err
	}
	// So do the private files of its sessions.
	private := filepath.Join(dataDirectory, "private")
	if err := os.MkdirAll(private, 0700); err != nil {
		return nil, err
	}
	leftovers, err := fs.Glob(os.DirFS(private), runner.PrivatePrefix+"*")
	for _, name := range leftovers {
		err = errors.Join(err, os.RemoveAll(filepath.Join(private, name)))
	}
	if err != nil {
		return nil, err
	}
	discoverProviders(ctx, providers, temp, private)
	keepProviders := false
	defer func() {
		if !keepProviders {
			_ = providers.close()
		}
	}()
	workspaces, err := workspace.New(filepath.Join(dataDirectory, "worktrees"))
	if err != nil {
		return nil, err
	}
	workspaces.Dropped = runner.ForgetSession
	router := providers.router()
	if len(router.Providers) == 0 {
		return nil, errors.New("no installed provider passed its local startup probe")
	}
	programs, err := tools.Open(ctx, filepath.Join(dataDirectory, "tools"))
	if err != nil {
		return nil, err
	}
	executor, err := checks.New(checks.Config{DataDir: filepath.Join(dataDirectory, "checks"), TempOwner: temp, Programs: filepath.Join(dataDirectory, "tools"), Private: private})
	if err != nil {
		return nil, err
	}
	snapshot, err := database.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	engine, err := project.New(project.Config{
		MCPProxy: binding.proxy, MCPProxyURL: binding.url, PullRequests: binding.pulls, ProgramsWriting: platform.ProgramsWriting,
		Store: database, Runner: router, Checks: executor, Workspaces: workspaces,
		ProjectsDir: projects, ContextDir: contextDirectory, Schemas: schemas.Files, Prompts: prompts.Files,
		WorkerLimit: snapshot.Settings.WorkerLimit, CostPolicy: providers.costPolicy, CostUsage: providers.usageView,
		WorkActivity: platformRuntime.WorkActivity, Skills: library, Programs: programs,
		AdmitWork: func(path string) error {
			settings, err := database.Settings(ctx)
			if err != nil {
				return err
			}
			return platformRuntime.AdmitWork(path, settings.FreeFloorGB)
		},
	})
	if err != nil {
		return nil, err
	}
	keepProviders = true
	return &agentRuns{engine: engine, router: router, workspaces: workspaces}, nil
}
