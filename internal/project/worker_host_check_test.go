package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestWorkerHostCheckUsesOnlyApprovedFrozenAttempt(t *testing.T) {
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	part := state.Plan.Parts[0]
	part.Check.Command = "test -s candidate.txt"
	prepare := "npm-install"
	part.Prepare = &prepare
	state.Plan.Parts[0] = part
	state.Attempts = make(map[string]workspace.Worktree)
	attempt, err := e.preparePartAttempt(ctx, state, part)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(attempt.Path, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("candidate.txt", "expected")
	allow := false
	calls := 0
	e.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		calls++
		if !req.ChecksOutsideSandbox || !req.Warm || req.Worktree == attempt.Path ||
			req.Command != part.Check.Command || req.OutsidePrepare != "npm-ci" || req.OutsideAuthorization == nil || req.OutsideVerify == nil {
			t.Fatal("app check was not confined to the exact approved snapshot")
		}
		if err := req.OutsideAuthorization(ctx); err != nil {
			return checks.Result{}, err
		}
		if err := req.OutsideVerify(ctx); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(req.Worktree, "candidate.txt")); err != nil || string(b) != "expected" {
			t.Fatalf("check received the wrong input: %q, %v", b, err)
		}
		if calls == 2 {
			write("candidate.txt", "changed during app check")
		}
		exit := 0
		return checks.Result{TreeID: req.TreeID, Command: req.Command, OutsideSandbox: true, Passed: true, ExitCode: &exit}, nil
	}}
	if _, _, err := e.runWorkerHostCheck(ctx, state, part, attempt, 1, nil); err == nil || calls != 0 {
		t.Fatal("a worker could run an app check without explicit project permission")
	}
	allow = true
	if _, err := e.cfg.Store.UpdateProjectWorkspaceSettings(ctx, state.RequesterID, state.ProjectID, nil, nil, nil, &allow); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.runWorkerHostCheck(ctx, state, part, attempt, 1, []workspace.WarmFolder{{Path: "node_modules/pkg", Mode: "copy"}}); err == nil || !strings.Contains(err.Error(), "overlaps node_modules") || calls != 0 {
		t.Fatal("a nested warm folder was allowed to overlap sandboxed npm hydration")
	}
	tree, result, err := e.runWorkerHostCheck(ctx, state, part, attempt, 1, []workspace.WarmFolder{{Path: "node_modules", Mode: "copy"}})
	if err != nil || tree == "" || !successfulNarrowCheck(result, tree, part.Check.Command) || calls != 1 {
		t.Fatalf("valid exact app proof rejected: %v", err)
	}
	if tree, _, err := e.runWorkerHostCheck(ctx, state, part, attempt, 2, nil); err == nil || tree != "" {
		t.Fatal("proof survived a changed worker checkout")
	}
	state.Plan.Parts[0].Check.Command = "test -f different.txt"
	if _, _, err := e.runWorkerHostCheck(ctx, state, part, attempt, 3, nil); err == nil || calls != 2 {
		t.Fatal("a stale plan command reached the app executor")
	}

	allow = false
	if _, err := e.cfg.Store.UpdateProjectWorkspaceSettings(ctx, state.RequesterID, state.ProjectID, nil, nil, nil, &allow); err != nil {
		t.Fatal(err)
	}
	state.Plan.Parts[0] = part
	if _, _, err := e.runWorkerHostCheck(context.WithoutCancel(ctx), state, part, attempt, 3, nil); err == nil || errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatal("revoked permission still allowed an app check")
	}
}

type hostProofWorker struct {
	open  func(runner.SessionOptions)
	start func(runner.TurnOptions) (*runner.Turn, error)
	close func()
}

func (r hostProofWorker) Open(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	r.open(opts)
	return r, nil
}

func (r hostProofWorker) Start(_ context.Context, opts runner.TurnOptions) (*runner.Turn, error) {
	return r.start(opts)
}

func (r hostProofWorker) Close(_ context.Context) error {
	r.close()
	return nil
}

type hostProofRunner struct{ worker hostProofWorker }

func (r hostProofRunner) Open(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	return r.worker.Open(ctx, opts)
}

func (r hostProofRunner) Close() error { return nil }

func TestWorkerHostCheckRealFailureFeedsSandboxedRepair(t *testing.T) {
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	e.slots = make(chan struct{}, 1)
	e.consults = newConsultRegistry()
	state.Delivery = nil
	state.Allowance = 10
	part := state.Plan.Parts[0]
	part.Check.Command = "test -s candidate.txt"
	state.Plan.Parts[0] = part
	state.Attempts = make(map[string]workspace.Worktree)
	if err := e.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	optIn := true
	if _, err := e.cfg.Store.UpdateProjectWorkspaceSettings(ctx, state.RequesterID, state.ProjectID, nil, nil, nil, &optIn); err != nil {
		t.Fatal(err)
	}
	attempt, err := e.preparePartAttempt(ctx, state, part)
	if err != nil {
		t.Fatal(err)
	}
	turns, checksRun := 0, 0
	active := false
	fixture := &policyFixtureRunner{response: `{"status":"done","summary":"wrote the candidate","prepare":null,"blocker":null}`}
	e.cfg.Runner = hostProofRunner{worker: hostProofWorker{
		open: func(opts runner.SessionOptions) {
			if active || opts.WritableRoot != attempt.Path || opts.CWD != attempt.Path || opts.UseHomeFolder {
				t.Fatal("worker scope widened or overlapping worker process")
			}
			active = true
		},
		start: func(opts runner.TurnOptions) (*runner.Turn, error) {
			turns++
			if opts.PlannedCheck != nil || strings.Contains(opts.Input, part.Check.Command) {
				t.Fatal("app-owned planned check was also delegated to the worker")
			}
			if turns == 2 && (!strings.Contains(opts.Input, "status 17") || !strings.Contains(opts.Input, "real fixture failure")) {
				t.Fatalf("repair missed actual failed check evidence: %q", opts.Input)
			}
			if err := os.WriteFile(filepath.Join(attempt.Path, "candidate.txt"), []byte{byte('0' + turns)}, 0600); err != nil {
				t.Fatal(err)
			}
			return policyFixtureChannel{runner: fixture}.Start(ctx, opts)
		},
		close: func() { active = false },
	}}
	e.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		checksRun++
		if active || !req.ChecksOutsideSandbox || !req.Warm || req.OutsidePrepare != "" || req.Command != part.Check.Command ||
			req.OutsideAuthorization(ctx) != nil || req.OutsideVerify(ctx) != nil {
			t.Fatal("app did not run the exact authorized check after worker settlement")
		}
		exit, output := 0, ""
		if checksRun == 1 {
			exit, output = 17, "real fixture failure"
		}
		return checks.Result{TreeID: req.TreeID, Command: req.Command, ExitCode: &exit, Passed: exit == 0, Stderr: output, OutsideSandbox: true}, nil
	}}
	result := e.runPart(ctx, state, part, attempt, filepath.Join(t.TempDir(), "packet"))
	if result.err != nil || !result.observedProof || !result.check.OutsideSandbox || turns != 2 || checksRun != 2 {
		t.Fatalf("worker repair failed: %v, turns %d, checks %d", result.err, turns, checksRun)
	}
}
