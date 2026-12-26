package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/shell"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

func TestRunCheckRunsInTheWorkersFolderAndLeavesItAsItWas(t *testing.T) {
	t.Parallel()
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	part := state.Plan.Parts[0]
	part.Check = checkSpec{Command: "test -s candidate.txt", Timeout: 30}
	state.Plan.Parts[0] = part
	tree, err := e.cfg.Workspaces.Prepare(ctx, state.Repository, "")
	if err != nil {
		t.Fatal(err)
	}
	state.Attempts = map[string]workspace.Worktree{part.ID: tree}
	file := filepath.Join(tree.Path, "candidate.txt")
	if err := os.WriteFile(file, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err := e.cfg.Store.UpdateProjectSettings(ctx, state.ProjectID, nil, nil, nil, &on, nil); err != nil {
		t.Fatal(err)
	}
	c, err := e.workerCheckTool(state, part, tree)
	if err != nil {
		t.Fatal(err)
	}
	defer c.commands.Open(ctx)()
	calls := 0
	e.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		calls++
		if req.Command != part.Check.Command || req.Worktree != tree.Path || !req.ChecksOutsideSandbox ||
			req.TreeID == "" || req.UseHomeFolder {
			t.Fatal("the check outside the sandbox did not run in the worker's folder with the separate HOME setting")
		}
		if data := gittest.Git(t, state.Repository.Folder, "show", req.TreeID+":candidate.txt"); data != "before" {
			t.Fatalf("the check's commit does not hold the worker's files: %q", data)
		}
		if err := os.WriteFile(file, []byte("written by check"), 0600); err != nil {
			t.Fatal(err)
		}
		exit := 0
		return checks.Result{TreeID: req.TreeID, Command: req.Command, ExitCode: &exit, Passed: true, OutsideSandbox: true}, nil
	}}
	for i := 0; i < 2; i++ {
		if output, err := c.tool().Handle(ctx, []byte(`{}`)); err != nil || !strings.Contains(output, "Check passed") || calls != 1 {
			t.Fatalf("the check failed or ran twice for the same files: %q, %v, %d", output, err, calls)
		}
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "before" {
		t.Fatalf("the check changed the worker's files: %v", err)
	}
	// Only a pass is reused: what was missing may be installed by now, in a
	// folder Git ignores.
	c.last.Passed = false
	if _, err := c.tool().Handle(ctx, []byte(`{}`)); err != nil || calls != 2 {
		t.Fatalf("a failed check wasn't run again: %v, %d", err, calls)
	}
	calls = 1
	if proof, err := c.result(ctx); err != nil || !proof.Passed || calls != 1 {
		t.Fatal("proof lookup did not reuse the submitted input evidence")
	}
	if err := os.WriteFile(file, []byte("edited after the check"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.result(ctx); err == nil || calls != 1 {
		t.Fatal("proof lookup accepted changed files or reran the check")
	}
	e.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		return checks.Result{TreeID: req.TreeID, Command: req.Command, TimedOut: true}, nil
	}}
	if output, err := c.tool().Handle(ctx, []byte(`{}`)); err != nil || !strings.Contains(output, "its time limit of 30s") {
		t.Fatalf("the worker doesn't hear that its check ran out of time: %q, %v", output, err)
	}
}

// A check that fails while its worker reads a message is not run once more to
// tell the worker so. The call after that runs it again.
func TestACheckThatEndedDuringAMessageIsToldNotRepeated(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	part := state.Plan.Parts[0]
	part.Check = checkSpec{Command: "test -s candidate.txt", Timeout: 30}
	tree, err := e.cfg.Workspaces.Prepare(ctx, state.Repository, "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := e.workerCheckTool(state, part, tree)
	if err != nil {
		t.Fatal(err)
	}
	defer c.commands.Open(ctx)()
	runs := 0
	e.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
		runs++
		return checks.Result{TreeID: req.TreeID, Command: req.Command, Stdout: "no candidate"}, nil
	}}
	if _, err := c.run(ctx); err != nil || runs != 1 { // its call returned early
		t.Fatalf("%v, %d runs", err, runs)
	}
	for _, want := range []int{1, 2} {
		if said, err := c.tool().Handle(ctx, []byte(`{}`)); err != nil || !strings.Contains(said, "no candidate") || runs != want {
			t.Fatalf("%q %v, %d runs instead of %d", said, err, runs, want)
		}
	}
}

type workerHostFixture struct {
	retainedCheckFixture
	host func(context.Context, checks.Request) (checks.Result, error)
}

func (f workerHostFixture) RunWorkerCommand(ctx context.Context, req checks.Request) (checks.Result, error) {
	return f.host(ctx, req)
}

func TestWorkerRunCheckEngineRequiresWorkerCall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, provider string
		call, outside  bool
	}{
		{"missing proof never starts app check", "codex", false, false},
		{"worker tool uses proxy without connectors", "codex", true, false},
		{"Codex runs a command outside the sandbox", "codex", true, true},
		{"Claude runs a command outside the sandbox", "claude", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := tc.call
			ctx := t.Context()
			e, state, _ := checkedDelivery(t)
			e.slots = make(chan struct{}, 1)
			state.Delivery, state.Allowance = nil, 10
			part := state.Plan.Parts[0]
			part.Check, part.Narrow = checkSpec{Command: "test -s candidate.txt", Timeout: 30}, true
			state.Plan.Parts[0] = part
			state.Attempts = make(map[string]workspace.Worktree)
			if err := e.projectPlan(ctx, state); err != nil {
				t.Fatal(err)
			}
			attempt, err := e.preparePartAttempt(ctx, state, part)
			if err != nil {
				t.Fatal(err)
			}
			proxy := mcpproxy.New(mcpproxy.Config{})
			defer proxy.Close()
			const endpoint = "http://127.0.0.1:8412/api/mcp/proxy"
			e.cfg.MCPProxy, e.cfg.MCPProxyURL = proxy, endpoint
			turns, checksRun, hostCalls := 0, 0, 0
			setAccess := func(on bool) {
				t.Helper()
				if _, err := e.cfg.Store.UpdateProjectSettings(ctx, state.ProjectID, nil, nil, nil, &on, nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.outside {
				setAccess(true)
			}
			checker := retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
				checksRun++
				if req.Worktree != attempt.Path || req.TreeID == "" || req.Command != part.Check.Command {
					t.Fatalf("wrong plan or checkout: %+v", req)
				}
				exit := 0
				return checks.Result{TreeID: req.TreeID, Command: req.Command, ExitCode: &exit, Passed: true, OutsideSandbox: tc.outside}, nil
			}}
			e.cfg.Checks = workerHostFixture{checker, func(ctx context.Context, req checks.Request) (checks.Result, error) {
				hostCalls++
				if !tc.outside || req.Command != "pwd" || req.Worktree != attempt.Path || req.TreeID != "" || req.UseHomeFolder ||
					req.Timeout != 120*time.Second || !req.ChecksOutsideSandbox {
					t.Fatal("host command escaped the worker scope")
				}
				if err := errors.Join(os.Remove(filepath.Join(attempt.Path, ".git")), os.Mkdir(filepath.Join(attempt.Path, ".git"), 0o700)); err != nil {
					t.Fatal(err)
				}
				exit := 0
				return checks.Result{ExitCode: &exit, OutsideSandbox: true, Stdout: "worker directory"}, nil
			}}
			var token string
			fixture := &policyFixtureRunner{response: `{"status":"done","summary":"wrote the candidate","blocker":null}`}
			adapter := scriptedRunner(func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
				if opts.MCPProxy == nil || opts.ToolTimeout < 55*time.Second {
					t.Fatal("worker did not receive the internal tool")
				}
				token = opts.MCPProxy.Token
				return scriptedChannel(func(_ context.Context, opts runner.TurnOptions) (*runner.Turn, error) {
					turns++
					if !strings.Contains(opts.Input, "run_check") {
						t.Fatal("worker was given a competing native check")
					}
					gittest.Write(t, attempt.Path, "candidate.txt", "worker output")
					if call {
						session := ""
						request := func(body string) *httptest.ResponseRecorder {
							t.Helper()
							r := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
							r.RemoteAddr = "127.0.0.1:33333"
							r.Header.Set("Authorization", "Bearer "+token)
							r.Header.Set("Content-Type", "application/json")
							r.Header.Set("Accept", "application/json, text/event-stream")
							r.Header.Set("MCP-Protocol-Version", "2025-03-26")
							if session != "" {
								r.Header.Set("Mcp-Session-Id", session)
							}
							w := httptest.NewRecorder()
							proxy.ServeHTTP(w, r)
							if w.Code >= 300 {
								t.Fatalf("MCP request rejected: HTTP %d: %s", w.Code, w.Body.String())
							}
							return w
						}
						hello := request(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`)
						session = hello.Header().Get("Mcp-Session-Id")
						request(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
						list := request(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
						if !strings.Contains(list.Body.String(), "run_check") || strings.Contains(list.Body.String(), "run_host_command") != tc.outside {
							t.Fatal("worker tools did not match project approval")
						}
						if tc.outside {
							resp := request(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"run_host_command","arguments":{"command":"pwd"}}}`)
							if !strings.Contains(resp.Body.String(), "worker directory") || hostCalls != 1 {
								t.Fatalf("ordinary command after refusal failed: %s", resp.Body.String())
							}
							if head := gittest.Git(t, attempt.Path, "rev-parse", "HEAD"); head != attempt.Base {
								t.Fatalf("a repository the command made stayed in the copy, at %s", head)
							}
						}
						for _, call := range []string{
							`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"run_check","arguments":{}}}`,
							`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"run_check","arguments":{}}}`,
						} {
							result := request(call)
							if !strings.Contains(result.Body.String(), "Check passed") {
								t.Fatalf("missing check result in tool response: %s", result.Body.String())
							}
						}
					}
					return policyFixtureChannel{runner: fixture}.Start(ctx, opts)
				}), nil
			})
			e.cfg.Runner = &runner.Router{
				Providers: map[string]runner.Runner{tc.provider: adapter},
				Resolve: func(ctx context.Context, opts runner.SessionOptions) (runner.SessionOptions, error) {
					opts.Provider = tc.provider
					return opts, nil
				},
			}
			result := e.runPart(ctx, state, part, attempt, false, filepath.Join(t.TempDir(), "packet"))
			if turns != 1 {
				t.Fatalf("worker used %d turns for the same proof", turns)
			}
			if !call {
				if result.err == nil || checksRun != 0 {
					t.Fatalf("missing worker proof caused an app run or passed: %v, checks %d", result.err, checksRun)
				}
				return
			}
			if result.err != nil || !result.check.Passed || checksRun != 1 {
				t.Fatalf("failed to capture worker proof: %v, checks %d", result.err, checksRun)
			}
		})
	}
}

// The check needs what another worker finished after this one began. The part
// is still combined as only its own work.
func TestAWorkerBuildsOnWhatTheOthersFinished(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	e.cfg.Checks = shellChecks{}
	state.Delivery, state.Allowance, state.Attempts = nil, 10, map[string]workspace.Worktree{}
	part := state.Plan.Parts[0]
	part.Check, part.Narrow = checkSpec{Command: "test -s theirs.txt && test -s mine.txt", Timeout: 30}, true
	state.Plan.Parts[0] = part
	if err := e.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	attempt, err := e.preparePartAttempt(ctx, state, part)
	if err != nil {
		t.Fatal(err)
	}
	var tool *workerCheckTool
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(context.Context, runner.SessionOptions) (runner.Channel, error) {
		return scriptedChannel(func(ctx context.Context, _ runner.TurnOptions) (*runner.Turn, error) {
			gittest.Write(t, attempt.Path, "mine.txt", "mine\n")
			integrateFiles(t, e.cfg.Workspaces, state.Repository, gittest.Files{"theirs.txt": "theirs\n"})
			tool = ctx.Value(workerRunCheckKey{}).(*workerCheckTool)
			if said, err := tool.updateTool(state).Handle(ctx, json.RawMessage(`{}`)); err != nil || !strings.Contains(said, "theirs.txt") {
				t.Errorf("the worker was told %q, %v", said, err)
			}
			if err := callRunCheck(ctx); err != nil {
				return nil, err
			}
			return jsonTurn(workerReport{Status: "done", Summary: "Done."})
		}), nil
	})}}
	result := e.runPart(ctx, state, part, attempt, false, filepath.Join(t.TempDir(), "packet"))
	if result.err != nil {
		t.Fatal(result.err)
	}
	own, err := e.cfg.Workspaces.ChangedFiles(ctx, state.Repository, result.tree.Base, result.commit)
	if err != nil || len(own) != 1 || own[0] != "mine.txt" || state.Attempts[part.ID].Base != result.tree.Base {
		t.Fatalf("the part's work is %v, %v", own, err)
	}
	// A new plan starts the part in another folder while the worker fetches.
	delete(state.Attempts, part.ID)
	integrateFiles(t, e.cfg.Workspaces, state.Repository, gittest.Files{"more.txt": "more\n"})
	if said, err := tool.update(ctx, state); err == nil || len(state.Attempts) != 0 {
		t.Fatalf("a folder the plan dropped is the part's again: %q, %v", said, state.Attempts)
	}
}

// noWorkerCommands completes a check fixture that runs no worker commands.
type noWorkerCommands struct{}

func (noWorkerCommands) RunWorkerCommand(context.Context, checks.Request) (checks.Result, error) {
	return checks.Result{}, errors.New("unexpected worker command")
}

// shellChecks stands in for the installed check executor: it runs each check
// with the app's shell in the worker's folder. merged, when set, records and passes
// the app's merged checks instead.
type shellChecks struct {
	noWorkerCommands
	merged func(checks.Request)
}

func (f shellChecks) Run(ctx context.Context, req checks.Request) (checks.Result, error) {
	code := 0
	result := checks.Result{TreeID: req.TreeID, Command: req.Command, ExitCode: &code}
	if f.merged != nil {
		f.merged(req)
		result.Passed = true
		return result, nil
	}
	argv, err := shell.Argv(req.Command)
	if err != nil {
		return checks.Result{}, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = req.Worktree
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return checks.Result{}, err
	}
	code = cmd.ProcessState.ExitCode()
	result.Passed, result.Stdout = code == 0, string(out)
	return result, nil
}

// callRunCheck does what a worker does after its last edit: call run_check.
func callRunCheck(ctx context.Context) error {
	tool, _ := ctx.Value(workerRunCheckKey{}).(*workerCheckTool)
	if tool == nil {
		return errors.New("the worker turn has no run_check tool")
	}
	_, err := tool.tool().Handle(ctx, json.RawMessage(`{}`))
	return err
}

// Commands that may take long take turns, and others don't wait for them.
func TestLongCommandsWaitForRoomOnTheComputer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := newEngine(Config{})
		e.heavy = make(chan struct{}, 1)
		leave := e.room(t.Context(), time.Hour)
		e.room(t.Context(), longCommand)()
		began, started := time.Now(), make(chan func(), 1)
		next := func() { started <- e.room(t.Context(), time.Hour) }
		go next()
		synctest.Wait()
		if len(started) != 0 {
			t.Fatal("a second long command didn't wait")
		}
		leave()
		leave = <-started
		go next()
		(<-started)()
		if waited := time.Since(began); waited != longestWait {
			t.Fatalf("a command waited %v", waited)
		}
		leave()
	})
}

// What the operator allows or takes back counts from an agent's next command,
// without a new session.
func TestCommandsUseTheAccessOfTheMoment(t *testing.T) {
	t.Parallel()
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	set := func(home, outside bool) {
		t.Helper()
		if _, err := e.cfg.Store.UpdateProjectSettings(ctx, state.ProjectID, nil, nil, &home, &outside, nil); err != nil {
			t.Fatal(err)
		}
	}
	set(false, true)
	tree, err := e.cfg.Workspaces.Prepare(ctx, state.Repository, "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := e.workerCheckTool(state, state.Plan.Parts[0], tree)
	if err != nil {
		t.Fatal(err)
	}
	defer c.commands.Open(ctx)()
	var got []checks.Request
	exit := 0
	run := func(req checks.Request) (checks.Result, error) {
		got = append(got, req)
		return checks.Result{ExitCode: &exit}, nil
	}
	e.cfg.Checks = workerHostFixture{retainedCheckFixture{run: run}, func(_ context.Context, req checks.Request) (checks.Result, error) { return run(req) }}
	command := func() error {
		_, err := c.hostCommandTool().Handle(ctx, []byte(`{"command":"true","doing":"Trying"}`))
		return err
	}
	for _, home := range []bool{false, true} {
		set(home, true)
		if err := command(); err != nil {
			t.Fatal(err)
		}
		if _, err := c.tool().Handle(ctx, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		for _, req := range got {
			if req.UseHomeFolder != home || !req.ChecksOutsideSandbox {
				t.Fatalf("home %v: ran with %+v", home, req)
			}
		}
		got = nil
	}
	set(true, false)
	if err := command(); err == nil || len(got) != 0 {
		t.Fatalf("a command ran outside the sandbox after that was turned off: %v", err)
	}
	if _, err := c.tool().Handle(ctx, []byte(`{}`)); err != nil || len(got) != 1 || got[0].ChecksOutsideSandbox {
		t.Fatalf("the check didn't go back into the sandbox: %+v %v", got, err)
	}
}
