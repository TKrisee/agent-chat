package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestAnInterruptedWorkerTurnIsNotRetried(t *testing.T) {
	t.Parallel()
	e, _, _ := checkedDelivery(t)
	starts := 0
	ch := scriptedChannel(func(context.Context, runner.TurnOptions) (*runner.Turn, error) {
		if starts++; starts == 1 {
			return scriptedTurn(runner.Event{Kind: runner.EventEnd, Outcome: runner.OutcomeInterrupted}), nil
		}
		return finalTurn([]byte(`{"status":"done"}`)), nil
	})
	var report struct{ Status string }
	err := e.askValid(t.Context(), ch, nil, "WorkerReport", "Current assignment", &report, func() error { return nil })
	var outcome *modelOutcomeError
	if !errors.As(err, &outcome) || outcome.Outcome != runner.OutcomeInterrupted || starts != 1 {
		t.Fatalf("provider-confirmed interruption retried: %v, starts=%d", err, starts)
	}
}

// A corrected turn decodes into the same result value. A null in the
// correction clears the rejected answer's field instead of keeping it.
func TestCorrectedTurnDropsTheRejectedAnswer(t *testing.T) {
	t.Parallel()
	e, _, _ := checkedDelivery(t)
	answers := []string{`{"status":"blocked","summary":"First try"}`, `{"status":"done","summary":null}`}
	ch := scriptedChannel(func(context.Context, runner.TurnOptions) (*runner.Turn, error) {
		answer := answers[0]
		answers = answers[1:]
		return finalTurn([]byte(answer)), nil
	})
	var report workerReport
	err := e.askValid(t.Context(), ch, nil, "WorkerReport", "Current assignment", &report, func() error {
		if report.Status != "done" {
			return errors.New("finish the part")
		}
		return nil
	})
	if err != nil || report.Summary != "" {
		t.Fatalf("the correction kept the rejected summary %q: %v", report.Summary, err)
	}
}

// failingWorkerRunner ends every worker turn with worker, or with outcome
// when worker is nil ("" closes the turn without a terminal event), and
// records each Lead prompt in leadPrompts.
func failingWorkerRunner(worker *workerReport, outcome string, leadPrompts *[]string) scriptedRunner {
	return func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		return scriptedChannel(func(_ context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			switch {
			case opts.Role == "lead":
				*leadPrompts = append(*leadPrompts, turn.Input)
				return jsonTurn(leadTurn{Questions: []question{{Text: "Should the worker try a smaller step?", Blocking: true}}})
			case worker != nil:
				return jsonTurn(worker)
			case outcome != "":
				return scriptedTurn(runner.Event{Kind: runner.EventEnd, Outcome: outcome, Text: "no output"}), nil
			}
			return scriptedTurn(), nil
		}), nil
	}
}

// A part that can't go on for any reason goes to the Lead with that reason, so
// an unattended milestone does not stop for the operator. Only a failure
// counts as one, not a worker that waits for something.
func TestAPartThatStopsGoesToTheLead(t *testing.T) {
	t.Parallel()
	blocked := &workerReport{Status: "blocked", Summary: "Stopped before editing.",
		Blocker: &blocker{Detail: "the API key file named in the goal does not exist"}}
	for name, tc := range map[string]struct {
		worker   *workerReport
		outcome  string
		want     string
		failures int
	}{
		"stalled":           {nil, runner.OutcomeStalled, runner.OutcomeStalled, 1},
		"blocked":           {blocked, "", "the API key file named in the goal does not exist", 0},
		"no terminal event": {nil, "", "closed without a terminal event", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newAnyRemoteProject(t, false, nil)
			var leadPrompts []string
			fake := failingWorkerRunner(tc.worker, tc.outcome, &leadPrompts)
			p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": fake}}
			if err := p.engine.execute(t.Context(), p.state); err != nil {
				t.Fatalf("a %s worker stopped the milestone instead of reaching the Lead: %v", name, err)
			}
			if err := answerChat(t, p.engine, p.state); err != nil {
				t.Fatal(err)
			}
			if len(leadPrompts) != 1 || !strings.Contains(leadPrompts[0], tc.want) ||
				!strings.Contains(leadPrompts[0], "it waits until you say how it goes on") {
				t.Fatalf("expected one Lead turn naming %q, got %q", tc.want, leadPrompts)
			}
			if p.state.Failures != tc.failures || p.state.Wait != nil || p.state.Control != "" {
				t.Fatalf("the %s worker was not handled as a part failure: failures=%d wait=%+v", name, p.state.Failures, p.state.Wait)
			}
		})
	}
}

// A part whose check passes without a change is finished: it costs no
// repair, and there is nothing of it to combine, re-apply or restore.
func TestPartThatChangesNothingIsFinishedWhenItsCheckPasses(t *testing.T) {
	ctx := t.Context()
	p := newAnyRemoteProject(t, false, func(string) string { return "" })
	test := p.state.Plan.Parts[0]
	test.ID, test.Dependencies = "p-together", []string{"p-main"}
	p.state.Plan.Parts = append(p.state.Plan.Parts, test)
	var review string
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		channel, err := p.fake(ctx, opts)
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			if strings.HasPrefix(turn.Input, "Review milestone") {
				review = turn.Input
			}
			if !strings.Contains(turn.Input, "Your part is p-together ") {
				return channel.Start(ctx, turn)
			}
			if err := callRunCheck(ctx); err != nil {
				return nil, err
			}
			return jsonTurn(workerReport{Status: "done", Summary: "Everything works together."})
		}), err
	})}}
	if err := p.engine.projectPlan(ctx, p.state); err != nil {
		t.Fatal(err)
	}
	p.state.Failures = 2 // a finished part ends the row
	if err := p.engine.runParts(ctx, p.state, "context"); err != nil || len(p.state.Completed) != 2 || p.state.Failures != 0 {
		t.Fatalf("finished %d parts, %d failures still count: %v", len(p.state.Completed), p.state.Failures, err)
	}
	// A revision that keeps the part re-applies nothing for it. Without the
	// saved plan, as after a crash, the next pass restores the saved parts.
	revised := p.state.Plan
	revised.Changes.Keep = []string{"p-together"}
	if err := p.engine.stageRevision(ctx, p.state, revised); err != nil {
		t.Fatal(err)
	}
	p.run(t)
	if data, err := os.ReadFile(filepath.Join(p.folder, "m1.txt")); err != nil || string(data) != "done\n" || p.state.Repairs != 0 {
		t.Fatalf("delivered %q with %d repairs: %v", data, p.state.Repairs, err)
	}
	if want := "These parts changed no file, whatever their summary says: p-together ("; !strings.Contains(review, want) {
		t.Fatalf("the Lead wasn't told which part changed nothing:\n%s", review)
	}
}

// When no part of a milestone changed a file, its parts run again: after the
// Lead's repairs, and after each Resume once those are used up.
func TestMilestoneThatChangesNothingRunsItsPartsAgain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := newAnyRemoteProject(t, false, nil)
	p.state.Plan.Parts[0].Check.Command = "true"
	workers := 0
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(context.Context, runner.SessionOptions) (runner.Channel, error) {
		return scriptedChannel(func(ctx context.Context, _ runner.TurnOptions) (*runner.Turn, error) {
			workers++
			if err := callRunCheck(ctx); err != nil {
				return nil, err
			}
			return jsonTurn(workerReport{Status: "done", Summary: "Added it."})
		}), nil
	})}}
	p.state.Repairs = 2
	for resume := 1; resume <= 2; resume++ {
		if err := p.engine.execute(ctx, p.state); err != nil || p.state.Wait == nil || p.state.Wait.Kind != waitPaused {
			t.Fatalf("a milestone without a change did not pause: %+v %v", p.state.Wait, err)
		}
		if workers != resume || len(p.state.Completed) != 0 {
			t.Fatalf("after %d passes %d workers ran and %d parts count as done", resume, workers, len(p.state.Completed))
		}
		p.state.resume()
	}
}

// The third failure in a row pauses the project with a message instead of
// asking the Lead again. Resume starts the count and the milestone's turns
// again.
func TestThirdFailureInARowPauses(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := newAnyRemoteProject(t, false, nil)
	var leadPrompts []string
	fake := failingWorkerRunner(nil, runner.OutcomeStalled, &leadPrompts)
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": fake}}
	p.state.Failures = 2
	if err := p.engine.execute(ctx, p.state); err != nil {
		t.Fatal(err)
	}
	if len(leadPrompts) != 0 || p.state.Wait == nil || p.state.Wait.Kind != waitPaused || !strings.Contains(p.chat(t), "The milestone is paused.") {
		t.Fatalf("a third failure did not pause: leads=%d wait=%+v\n%s", len(leadPrompts), p.state.Wait, p.chat(t))
	}
	p.state.Turns = p.state.Allowance
	resume, err := p.engine.cfg.Store.QueueControl(ctx, p.state.ProjectID, "resume", "resume")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.engine.handleControl(ctx, p.state, resume, "resume"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(p.engine.execute(ctx, p.state), answerChat(t, p.engine, p.state)); err != nil {
		t.Fatal(err)
	}
	if len(leadPrompts) != 1 {
		t.Fatalf("after Resume the Lead was asked %d times", len(leadPrompts))
	}
}

// Work the Lead adds to a running milestone brings its turns with it. Another
// try at what failed doesn't.
func TestAddedWorkBringsItsTurns(t *testing.T) {
	t.Parallel()
	s := &projectState{Plan: plan{Milestone: milestone{Number: 1}, Parts: make([]partSpec, 2)}, Roadmap: make([]milestone, 1), Allowance: 12, Turns: 5}
	grow := func(parts int) int {
		next := s.Plan
		next.Parts = make([]partSpec, parts)
		applyRevision(s, next)
		return s.Allowance
	}
	if got := grow(14); got != 48 || s.Turns != 5 {
		t.Fatalf("%d turns for 14 parts, %d used", got, s.Turns)
	}
	s.Failures = 1
	if got := grow(15); got != 48 {
		t.Fatalf("another try brought turns: %d", got)
	}
	s.Failures, s.Plan.Parts = 0, nil // nothing is left to do, and the review wants more
	if got := grow(20); got != 48 {
		t.Fatalf("the review's work brought turns: %d", got)
	}
}

// A Pause that arrives just before the Lead's repair turn refuses that turn.
func TestPauseRefusesARepairTurn(t *testing.T) {
	p := newAnyRemoteProject(t, false, func(string) string { return "" })
	ctx, pause := withPause(t.Context())
	var leadPrompts []string
	fake := failingWorkerRunner(nil, runner.OutcomeStalled, &leadPrompts)
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		if opts.Role == "lead" {
			pause.turn(true)
		}
		return fake(ctx, opts)
	})}}
	if _, err := p.engine.repairWorkFailure(ctx, p.state, &workFailure{errors.New("the check failed")}); !errors.Is(err, errInputPending) {
		t.Fatal(err)
	}
	if len(leadPrompts) != 0 || p.state.Wait != nil {
		t.Fatalf("the Lead was asked during a pause: leads=%d wait=%+v", len(leadPrompts), p.state.Wait)
	}
}

// The third failure holds the whole project, also when another part needs an
// access before or after it. A Deny ends that, and the Lead hears of it at once.
func TestADenyAfterTheThirdFailureReachesTheLead(t *testing.T) {
	t.Parallel()
	for name, cardFirst := range map[string]bool{"the card first": true, "the failure first": false} {
		t.Run(name, func(t *testing.T) {
			p := newAnyRemoteProject(t, false, nil)
			ctx, _ := withPause(t.Context())
			var leadPrompts []string
			p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": failingWorkerRunner(nil, runner.OutcomeStalled, &leadPrompts)}}
			ask := func() {
				if asked, err := p.engine.pauseForPermission(ctx, p.state, &accessNeed{access: "home_folder", role: "worker"}, "p-main"); err != nil || !asked {
					t.Fatalf("no card: %v", err)
				}
			}
			if cardFirst {
				ask()
			}
			handled(t, p.engine.pauseOnFailure(ctx, p.state, errors.New("the check failed")))
			if !cardFirst {
				ask()
			}
			p.state.setPause(ctx)
			if !p.state.Wait.asks() || !p.state.onHold() {
				t.Fatalf("the rest goes on: %+v", p.state.Wait)
			}
			answer, err := p.db.QueueAnswer(ctx, p.state.Wait.CardID, "deny", "", "decline_permission")
			handled(t, err)
			if err := p.engine.answerCard(ctx, p.state, answer); err != nil || len(leadPrompts) != 1 {
				t.Fatalf("the Lead was asked %d times: %v", len(leadPrompts), err)
			}
		})
	}
}

// A Deny while the Lead is in a talk waits for it as a message, so that it
// isn't lost, and nothing starts that would only run into it again.
func TestADenyWhileTheLeadIsBusyWaitsForIt(t *testing.T) {
	t.Parallel()
	p := newAnyRemoteProject(t, false, nil)
	ctx := t.Context()
	if asked, err := p.engine.pauseForPermission(ctx, p.state, &accessNeed{access: "home_folder", role: "worker"}, ""); err != nil || !asked {
		t.Fatalf("no card: %v", err)
	}
	answer, err := p.db.QueueAnswer(ctx, p.state.Wait.CardID, "deny", "", "decline_permission")
	handled(t, err)
	at := p.engine.takeLead(p.state)
	handled(t, p.engine.answerCard(ctx, p.state, answer))
	p.engine.leave(at)
	waiting, err := p.db.PendingProjectInputs(ctx)
	handled(t, err)
	if len(waiting) != 1 || p.state.addressee(waiting[0]) != leadID(p.state.ProjectID) || !strings.Contains(waiting[0].Detail, "Deny") {
		t.Fatalf("the Lead doesn't hear of it: %+v", waiting)
	}
	if err := p.engine.settled(ctx, p.state, leadTurn{Replies: []reply{{To: []string{"Worker 1"}, Text: "Go on without it."}}}, waiting); err == nil {
		t.Fatal("a reply settles it, although the plan still needs what was denied")
	}
	if ready, err := p.engine.nextParts(ctx, p.state, nil); err != nil || len(ready) != 0 || p.engine.parked(ctx, p.state) {
		t.Fatalf("starts %v, parked %v: %v", ready, p.engine.parked(ctx, p.state), err)
	}
}

// A failure while an access card is open keeps the card as the wait, and
// answering it lets the work go on, so the message says so instead of
// asking for a Resume that would change nothing.
func TestFailureWithAnOpenAccessCardSaysAnsweringGoesOn(t *testing.T) {
	t.Parallel()
	p := newAnyRemoteProject(t, false, nil)
	p.state.Wait = &operatorWait{Kind: waitAccess, CardID: "card", Payload: waitPayload{Parts: []string{"p-main"}}}
	if err := p.engine.pauseOnFailure(t.Context(), p.state, errors.New("the merged check failed")); err != nil {
		t.Fatal(err)
	}
	chat := p.chat(t)
	if p.state.Wait.Kind != waitAccess || strings.Contains(chat, "before resuming") || !strings.Contains(chat, "It goes on when you answer the open question.") {
		t.Fatalf("the message doesn't match what the open card does: wait=%+v\n%s", p.state.Wait, chat)
	}
}

// A pending /how explanation is not work input: it does not hold the Lead's
// repair of a failed milestone until Resume.
func TestPendingExplanationDoesNotHoldARepair(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := newAnyRemoteProject(t, false, nil)
	p.engine.cfg.Skills = seedSkills(t)
	how, err := p.db.Send(ctx, store.SendInput{ClientID: "how", ChannelID: p.state.ChannelID, Skill: "how", Text: "How does the scene work?"})
	if err != nil || !isNonWorkInput(how) {
		t.Fatalf("fixture explanation: %v", err)
	}
	var leadPrompts []string
	fake := failingWorkerRunner(nil, runner.OutcomeStalled, &leadPrompts)
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": fake}}
	if _, err := p.engine.repairWorkFailure(ctx, p.state, &workFailure{errors.New("the check failed")}); err != nil {
		t.Fatal(err)
	}
	if p.state.Repairs != 1 || len(leadPrompts) != 1 {
		t.Fatalf("a pending explanation held the repair: repairs=%d leads=%d", p.state.Repairs, len(leadPrompts))
	}
}

// stallingLeadRunner stalls the first stalls Lead turns, then answers as
// anyRemoteRunner does. leads counts the Lead turns.
func stallingLeadRunner(fake scriptedRunner, stalls int, leads *int) scriptedRunner {
	return func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		channel, err := fake.Open(ctx, opts)
		if err != nil || opts.Role != "lead" {
			return channel, err
		}
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			if *leads++; *leads > stalls {
				return channel.Start(ctx, turn)
			}
			return scriptedTurn(runner.Event{Kind: runner.EventEnd, Outcome: runner.OutcomeStalled, Text: "no output"}), nil
		}), nil
	}
}

// A stalled Lead turn runs again on the next pass, so an unattended milestone
// goes on. One that keeps stalling pauses with a message.
func TestStalledLeadTurnRunsAgainThenPauses(t *testing.T) {
	t.Parallel()
	for name, stalls := range map[string]int{"recovers": 1, "pauses": 10} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			p := newAnyRemoteProject(t, false, nil)
			leads := 0
			fake := stallingLeadRunner(p.fake, stalls, &leads)
			p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": fake}}
			if err := p.engine.execute(ctx, p.state); err != nil {
				t.Fatal(err)
			}
			if p.engine.parked(ctx, p.state) || p.state.Done || leads != 1 {
				t.Fatalf("a stalled Lead turn stopped the run: wait=%+v leads=%d", p.state.Wait, leads)
			}
			for p.engine.execute(ctx, p.state) == nil && !p.state.Done && !p.engine.parked(ctx, p.state) && leads < 5 {
			}
			if stalls == 1 {
				if !p.state.Done || leads != 2 {
					t.Fatalf("the retried Lead turn did not deliver: done=%v leads=%d", p.state.Done, leads)
				}
				return
			}
			if p.state.Done || p.state.Wait == nil || p.state.Wait.Kind != waitPaused || leads != 3 || !strings.Contains(p.chat(t), "paused") {
				t.Fatalf("a Lead that keeps stalling did not pause with a message: wait=%+v leads=%d\n%s", p.state.Wait, leads, p.chat(t))
			}
		})
	}
}
