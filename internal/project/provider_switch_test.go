package project

import (
	"context"
	"errors"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// limitedPart runs one part whose first worker, on codex, hits its usage
// limit. It returns how many codex and Claude workers were opened.
func limitedPart(t *testing.T, switchOn, otherAvailable bool) (e *Engine, state *projectState, codexOpens, claudeOpens int, err error) {
	t.Helper()
	e, state, _ = checkedDelivery(t)
	ctx := t.Context()
	part := state.Plan.Parts[0]
	part.Check.Command = "test -s independent.txt"
	part.Narrow = true // a small edit switches like any other part
	state.Plan.Parts = []partSpec{part}
	state.Delivery = nil
	state.Completed = map[string]partReceipt{}
	state.Attempts = make(map[string]workspace.Worktree)
	state.Allowance = 10
	if err := e.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cfg.Store.UpdateSettingsWithCatalog(ctx, store.SettingsPatch{SwitchWorkersOnLimit: &switchOn}, nil); err != nil {
		t.Fatal(err)
	}
	codex := scriptedRunner(func(context.Context, runner.SessionOptions) (runner.Channel, error) {
		codexOpens++
		return scriptedChannel(func(context.Context, runner.TurnOptions) (*runner.Turn, error) {
			return scriptedTurn(runner.Event{Kind: runner.EventEnd, Outcome: runner.OutcomeLimited, Text: "usage limit reached"}), nil
		}), nil
	})
	claude := connectorFixture(&claudeOpens)
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": codex, "claude": claude},
		Resolve: func(_ context.Context, opts runner.SessionOptions) (runner.SessionOptions, error) {
			opts.Provider = "codex"
			if opts.AvoidProvider == "codex" {
				if !otherAvailable {
					return opts, runner.ErrProviderUnavailable
				}
				opts.Provider = "claude"
			}
			return opts, nil
		}}
	e.cfg.WorkerLimit = 1
	e.slots = make(chan struct{}, 1)
	err = e.runParts(ctx, state, "fixture context")
	return e, state, codexOpens, claudeOpens, err
}

func TestWorkerLimitSwitchesToTheOtherProvider(t *testing.T) {
	t.Parallel()
	_, state, codex, claude, err := limitedPart(t, true, true)
	if err != nil || len(state.Completed) != 1 || codex != 1 || claude != 1 {
		t.Fatalf("the limited part did not run again on the other provider: %v (codex %d, claude %d)", err, codex, claude)
	}
	if got := state.Completed[state.Plan.Parts[0].ID].Provider; got != "claude" {
		t.Fatalf("the part was delivered from %q", got)
	}
}

func TestWorkerLimitWaitsWithoutSwitchOrOtherProvider(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                     string
		switchOn, otherAvailable bool
	}{{"setting off", false, true}, {"no other provider", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, state, _, claude, err := limitedPart(t, tc.switchOn, tc.otherAvailable)
			var outcome *modelOutcomeError
			if !errors.As(err, &outcome) || outcome.Outcome != runner.OutcomeLimited || outcome.Provider != "codex" ||
				len(state.Completed) != 0 || claude != 0 {
				t.Fatalf("the limit did not surface for the provider wait: %v", err)
			}
			handled, waitErr := e.waitForProvider(t.Context(), state, err)
			if !handled || waitErr != nil || state.Wait == nil || state.Wait.Kind != waitPaused {
				t.Fatalf("the usage limit did not wait: %v", waitErr)
			}
		})
	}
}
