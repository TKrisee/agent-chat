package project

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

func TestHomePermissionRetriesFailedEngineCheck(t *testing.T) {
	for _, decision := range []string{"allow_project_home", "keep_private_home", "stale"} {
		t.Run(decision, func(t *testing.T) {
			ctx := t.Context()
			e, s, _ := checkedDelivery(t)
			candidate := s.Delivery.Candidate.Candidate
			s.Delivery = nil
			s.Allowance = 10
			e.leads = map[string]runner.Channel{}
			e.leadMCP = map[string]string{}
			e.schemas = map[string][]byte{"LeadTurn": []byte("{}")}
			backend := &policyFixtureRunner{response: `{"replies":[],"questions":[{"text":"The test needs a Unity licence in HOME","assumption":null,"blocking":true,"request_home_folder":true}],"assumptions_changed":[],"review":null,"plan":null,"done":false}`}
			e.cfg.Runner = backend
			if err := e.cfg.Store.SetProjectProgress(ctx, store.OperatorID, s.ProjectID, store.ProjectProgress{Status: "running", StatusText: "Checking", Rev: s.Plan.Revision}); err != nil {
				t.Fatal(err)
			}
			private, approved := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(approved, "fixture-license"), []byte("synthetic"), 0600); err != nil {
				t.Fatal(err)
			}
			const line = `test "$(</dev/null cat "$HOME/fixture-license" 2>/dev/null)" = synthetic || { printf 'fixture licence missing'; exit 17; }`
			var saw []bool
			e.cfg.Checks = retainedCheckFixture{run: func(req checks.Request) (checks.Result, error) {
				saw = append(saw, req.UseHomeFolder)
				home := private
				if req.UseHomeFolder {
					home = approved
				}
				process := exec.CommandContext(ctx, "/bin/sh", "-c", req.Command)
				process.Dir = req.Worktree
				process.Env = []string{"HOME=" + home}
				out, err := process.CombinedOutput()
				code := 0
				if err != nil {
					exit, ok := err.(*exec.ExitError)
					if !ok {
						return checks.Result{}, err
					}
					code = exit.ExitCode()
				}
				return checks.Result{Command: req.Command, TreeID: req.TreeID, ExitCode: &code, Passed: code == 0, Stdout: string(out)}, nil
			}}
			spec := checkSpec{Command: line, Timeout: 10}
			first, err := e.checkMergedWarm(ctx, s, candidate, spec)
			if err != nil || first.ExitCode == nil || *first.ExitCode != 17 {
				t.Fatalf("expected genuine shell exit 17: %+v %v", first, err)
			}
			if err := e.noteWorkspaceCheckFailure(ctx, s, "merged", first); err != nil {
				t.Fatal(err)
			}
			handled, err := e.repairMechanicalFailure(ctx, s, checkFailure(first))
			if err != nil || !handled || !s.Parked || backend.calls != 1 {
				t.Fatalf("failed check did not park for Lead question: %v %v", handled, err)
			}
			cards, err := e.cfg.Store.OpenQuestions(ctx, store.OperatorID, s.ChannelID)
			if err != nil || len(cards) != 1 {
				t.Fatalf("expected one permission card: %v", err)
			}
			card := cards[0].Card.QuestionCard
			if !strings.Contains(card.Question, "Unity licence") || !strings.Contains(card.Question, "read your files") || !strings.Contains(backend.turns[0].Input, "fixture licence missing") {
				t.Fatal("missing failure evidence or exposure warning")
			}
			option := decision
			if decision == "stale" {
				option = "allow_project_home"
				off := false
				if _, err := e.cfg.Store.UpdateProjectPreferencesWithWorkspace(ctx, store.OperatorID, s.ProjectID, nil, nil, &off); err != nil {
					t.Fatal(err)
				}
			}
			answer, err := e.cfg.Store.QueueAnswer(ctx, store.OperatorID, cards[0].ID, fmt.Sprintf("answer-%s", decision), "", option)
			if err != nil {
				t.Fatal(err)
			}
			if err = e.answer(ctx, s, answer); err != nil {
				t.Fatal(err)
			}
			state, err := e.cfg.Store.ProjectWorkspace(ctx, store.OperatorID, s.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			if decision != "allow_project_home" {
				if state.UseHomeFolder || !s.Parked || backend.calls != 1 || len(s.Questions) != 0 {
					t.Fatal("denied or expired approval did not stay settled with private HOME")
				}
				return
			}
			if !state.UseHomeFolder || s.Parked || backend.calls != 1 {
				t.Fatal("accepted approval did not make engine runnable without another Lead turn")
			}
			retry, err := e.checkMergedWarm(ctx, s, candidate, spec)
			if err != nil || !retry.Passed || len(saw) != 2 || saw[0] || !saw[1] {
				t.Fatalf("same engine check did not pass after approved HOME: %+v %v", retry, err)
			}
		})
	}
}
