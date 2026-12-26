package project

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/prompts"
)

// reviewedMilestone is a milestone of one part, built by claude:sonnet while
// Codex can work too. It records who was asked for what.
type reviewedMilestone struct {
	anyRemoteProject
	outside   []bool   // whether the Reviewer could leave the sandbox
	home      []bool   // whether the Reviewer could use the home folder
	atWork    func()   // runs when the worker is at it
	reviewers []string // the models the Reviewer was opened on
	looks     []string // what the Reviewer was asked
	workers   int      // sessions of a worker
	turns     []string // what the worker was asked
	lead      string   // what the Lead's milestone review was asked

	open, openDuringFix bool // the Reviewer's session
}

// closingChannel tells when its session ends.
type closingChannel struct {
	scriptedChannel
	closed func()
}

func (c closingChannel) Close(context.Context) error {
	c.closed()
	return nil
}

// newReviewedMilestone has the Reviewer answer each look with review.
func newReviewedMilestone(t *testing.T, review func(look int, folder string) (finding, error)) *reviewedMilestone {
	t.Helper()
	m := &reviewedMilestone{anyRemoteProject: newAnyRemoteProject(t, false, nil)}
	e, part := m.engine, &m.state.Plan.Parts[0]
	model, effort := "claude:sonnet", "medium"
	part.Model, part.Effort, part.Narrow = &model, &effort, false
	part.Check.Command = "test -s page.txt"
	if err := errors.Join(e.projectPlan(t.Context(), m.state), e.save(t.Context(), m.state)); err != nil {
		t.Fatal(err)
	}
	prompt, err := prompts.Files.ReadFile("reviewer.md")
	if err != nil {
		t.Fatal(err)
	}
	e.prompts["reviewer"] = string(prompt)
	e.cfg.CostPolicy = func(context.Context, string) (costprofile.Policy, error) {
		return costprofile.New("balanced", "", store.CostProfile{}, []store.ProviderStatus{
			{Provider: "codex", Models: []store.ProviderModel{{ID: "gpt-main", IsDefault: true, Efforts: []string{"low", "medium"}}}},
			{Provider: "claude", Models: []store.ProviderModel{{ID: "sonnet", IsDefault: true, Efforts: []string{"low", "medium"}}}},
		}), nil
	}
	provider := scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		page := filepath.Join(opts.CWD, "page.txt")
		switch {
		case opts.Role == "lead":
			channel, err := m.fake.Open(ctx, opts)
			return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
				m.lead = turn.Input
				return channel.Start(ctx, turn)
			}), err
		case strings.HasPrefix(opts.DeveloperInstructions, "# Reviewer turn"):
			m.reviewers = append(m.reviewers, opts.Provider+":"+opts.Model)
			m.home = append(m.home, opts.UseHomeFolder)
			m.open = true
			if opts.KeepSession {
				t.Error("the Reviewer goes on with the worker's session")
			}
			return closingChannel{closed: func() { m.open = false }, scriptedChannel: func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
				m.looks = append(m.looks, turn.Input)
				m.outside = append(m.outside, leavesSandbox(ctx))
				if err := errors.Join(os.WriteFile(page, []byte("changed by trying it\n"), 0o600), os.WriteFile(filepath.Join(opts.CWD, "left.txt"), nil, 0o600)); err != nil {
					return nil, err
				}
				found, err := review(len(m.looks), opts.CWD)
				if err != nil {
					return nil, err
				}
				return jsonTurn(map[string]any{"tried": "I booked a day.", "message": found.Message, "detail": found.Detail, "files": found.Files})
			}}, nil
		}
		m.workers++
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			m.turns = append(m.turns, turn.Input)
			if m.atWork != nil {
				m.atWork()
			}
			message, body := "People can book a day now.", "any day\n"
			if len(m.turns) > 1 {
				m.openDuringFix = m.open
				message, body = "Fixed. Past days are blocked.", "days to come\n"
				if before, _ := os.ReadFile(page); string(before) != "any day\n" || !gone(filepath.Join(opts.CWD, "left.txt")) {
					t.Errorf("the worker's folder isn't as it left it: %q", before)
				}
			}
			if err := errors.Join(os.WriteFile(page, []byte(body), 0o600), callRunCheck(ctx)); err != nil {
				return nil, err
			}
			return jsonTurn(workerReport{Status: "done", Summary: message, Message: &message})
		}), nil
	})
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": provider, "claude": provider},
		Resolve: func(_ context.Context, opts runner.SessionOptions) (runner.SessionOptions, error) {
			opts.Provider = cmp.Or(opts.Provider, "claude")
			return opts, nil
		}}
	return m
}

func (m *reviewedMilestone) read(t *testing.T) string {
	t.Helper()
	log, err := m.engine.chatLog(t.Context(), m.state.ProjectID, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return log
}

var pastDays = finding{Message: "I could book yesterday. Please block past days.", Detail: "POST /book with day=2020-01-01 answers 200."}

func TestWhatTheReviewerFindsGoesBackToTheSameWorker(t *testing.T) {
	t.Parallel()
	m := newReviewedMilestone(t, func(look int, folder string) (finding, error) {
		if look == 1 {
			shown := pastDays
			shown.Files = []string{"yesterday.png"}
			return shown, os.WriteFile(filepath.Join(folder, "yesterday.png"), imageFixturePNG(t), 0o600)
		}
		return finding{}, nil
	})
	m.run(t)
	_, picture, _ := strings.Cut(m.turns[1], "[attached: ")
	picture, _, _ = strings.Cut(picture, "]")
	if data, err := os.ReadFile(picture); err != nil || !bytes.Equal(data, imageFixturePNG(t)) {
		t.Fatalf("the worker can't open the Reviewer's picture %q: %v", picture, err)
	}
	if !slices.Equal(m.reviewers, []string{"codex:gpt-main", "codex:gpt-main"}) {
		t.Fatalf("want a session of the other provider for each look, got %q", m.reviewers)
	}
	if m.workers != 1 || len(m.turns) != 2 || !strings.Contains(m.turns[1], pastDays.Message) || !strings.Contains(m.turns[1], pastDays.Detail) {
		t.Fatalf("the findings aren't the next turn of the same worker: %d sessions, turns %q", m.workers, m.turns)
	}
	if len(m.looks) != 2 || !strings.Contains(m.looks[1], "Fixed. Past days are blocked.") {
		t.Fatalf("the Reviewer didn't look again with the worker's answer: %q", m.looks)
	}
	chat := m.read(t)
	if !strings.Contains(chat, "Reviewer → Worker 1 (finished): "+pastDays.Message) || !strings.Contains(chat, "Worker 1 → Reviewer: Fixed. Past days are blocked.") {
		t.Fatalf("the chat doesn't show the review:\n%s", chat)
	}
	if body, err := os.ReadFile(filepath.Join(m.folder, "page.txt")); err != nil || string(body) != "days to come\n" || !gone(filepath.Join(m.folder, "left.txt")) {
		t.Fatalf("delivered %q %v", body, err)
	}
	if waiting, err := m.db.PendingProjectInputs(t.Context()); err != nil || slices.ContainsFunc(waiting, func(message store.Message) bool { return message.TargetMemberID != "" && message.Skill == "" }) {
		t.Fatalf("the review's messages wait to be handed over again: %+v %v", waiting, err)
	}
	if strings.Contains(m.lead, "Still open") || !strings.Contains(m.lead, "nothing left to fix. What it tried: I booked a day.") {
		t.Fatalf("the Lead's review doesn't know that the part is fine:\n%s", m.lead)
	}
}

// A finding that the milestone has no turn left for goes to the Lead, and the
// part, whose check passed, still counts.
func TestAFindingWithoutATurnLeftGoesToTheLead(t *testing.T) {
	t.Parallel()
	m := newReviewedMilestone(t, func(int, string) (finding, error) { return pastDays, nil })
	m.state.Allowance = 2
	m.run(t)
	if len(m.turns) != 1 || !strings.Contains(m.lead, "no turn left") || !strings.Contains(m.lead, pastDays.Message) {
		t.Fatalf("%d worker turns; the Lead was asked:\n%s", len(m.turns), m.lead)
	}
}

// What the Reviewer started must not go on beside the worker's next turn, and
// a Pause starts no look.
func TestTheReviewerIsGoneBeforeTheWorkGoesOn(t *testing.T) {
	t.Parallel()
	m := newReviewedMilestone(t, func(look int, _ string) (finding, error) {
		if look == 1 {
			return pastDays, nil
		}
		return finding{}, nil
	})
	m.run(t)
	if m.openDuringFix {
		t.Fatal("the Reviewer's session was open while the worker fixed the part")
	}
	paused, pause := withPause(t.Context())
	pause.turn(true)
	r := &partReview{Engine: m.engine, state: m.state, result: &partResult{}}
	if found, err := r.look(paused, ""); found != nil || err != nil || len(m.looks) != 2 {
		t.Fatalf("a look started during a Pause: %v %v", found, err)
	}
}

// Where the project allows it, the Reviewer can start what the sandbox
// refuses, such as a game engine's editor.
func TestTheReviewerLeavesTheSandboxOnlyWhereTheProjectAllowsIt(t *testing.T) {
	t.Parallel()
	for _, allowed := range []bool{false, true} {
		m := newReviewedMilestone(t, func(int, string) (finding, error) { return finding{}, nil })
		if _, err := m.db.UpdateProjectSettings(t.Context(), m.state.ProjectID, nil, nil, nil, &allowed, nil); err != nil {
			t.Fatal(err)
		}
		m.run(t)
		if !slices.Equal(m.outside, []bool{allowed}) {
			t.Errorf("allowed=%v: the Reviewer's sessions could leave the sandbox: %v", allowed, m.outside)
		}
	}
}

// The Reviewer tries the work with the settings of now, not those the worker began with.
func TestTheReviewerUsesTheHomeFolderTheProjectAllowsNow(t *testing.T) {
	t.Parallel()
	for _, allowed := range []bool{false, true} {
		m := newReviewedMilestone(t, func(int, string) (finding, error) { return finding{}, nil })
		set := func(home bool) {
			if _, err := m.db.UpdateProjectSettings(t.Context(), m.state.ProjectID, nil, nil, &home, nil, nil); err != nil {
				t.Error(err)
			}
		}
		set(!allowed)
		m.atWork = func() { set(allowed) }
		m.run(t)
		if !slices.Equal(m.home, []bool{allowed}) {
			t.Errorf("allowed=%v: the Reviewer's sessions could use the home folder: %v", allowed, m.home)
		}
	}
}

// stopInReview stops the work while the Reviewer has its first look.
func stopInReview(t *testing.T, later func(look int) finding) *reviewedMilestone {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	m := newReviewedMilestone(t, func(look int, _ string) (finding, error) {
		if look == 1 {
			stop()
			return finding{}, ctx.Err()
		}
		return later(look), nil
	})
	if err := m.engine.executeMilestone(ctx, m.state); !errors.Is(err, context.Canceled) || len(m.looks) != 1 {
		t.Fatalf("the stop didn't end the review: %v, %d looks", err, len(m.looks))
	}
	return m
}

func TestFinishedWorkGoesBackToTheReviewerAfterAStop(t *testing.T) {
	t.Parallel()
	m := stopInReview(t, func(look int) finding {
		if look == 2 {
			return pastDays
		}
		return finding{}
	})
	m.run(t)
	if len(m.looks) != 3 || len(m.turns) != 2 {
		t.Fatalf("%d looks and %d worker turns, want 3 and 2", len(m.looks), len(m.turns))
	}
	if goal := m.state.Plan.Parts[0].Goal; !strings.Contains(m.turns[1], goal) || !strings.Contains(m.turns[1], pastDays.Message) {
		t.Fatalf("the worker's new session doesn't know its part or what the Reviewer found:\n%s", m.turns[1])
	}
}

func TestAWorkerGoesOnAfterAStopWhenItHasMoreToDo(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*reviewedMilestone) error{
		"a message": func(m *reviewedMilestone) error {
			_, _, err := m.engine.say(t.Context(), store.ChatPost{ProjectID: m.state.ProjectID, From: leadID(m.state.ProjectID),
				To: workerID(m.state.partID(m.state.Plan.Parts[0].ID)), Text: "Please block past days too."})
			return err
		},
		"a new plan": func(m *reviewedMilestone) error {
			next := m.state.Plan
			next.Revision++
			next.Changes.Cancel = []string{next.Parts[0].ID}
			applyRevision(m.state, next)
			part := next.Parts[0]
			return errors.Join(m.engine.projectPlan(t.Context(), m.state), m.engine.save(t.Context(), m.state),
				m.engine.partProgress(t.Context(), m.state, part, "running", "", m.state.Attempts[part.ID], "", "")) // stopped again before its worker said anything
		},
	} {
		m := stopInReview(t, func(int) finding { return finding{} })
		packet, err := m.engine.contextPacket(t.Context(), m.state)
		if err := errors.Join(err, change(m), m.engine.runParts(t.Context(), m.state, packet)); err != nil {
			t.Fatal(err)
		}
		if len(m.turns) != 2 || len(m.looks) != 2 {
			t.Errorf("%s: %d worker turns and %d looks, want 2 and 2", name, len(m.turns), len(m.looks))
		}
	}
}

func TestAfterTwoLooksTheLeadDecides(t *testing.T) {
	t.Parallel()
	m := newReviewedMilestone(t, func(int, string) (finding, error) { return pastDays, nil })
	m.run(t)
	if len(m.looks) != 2 || len(m.turns) != 2 {
		t.Fatalf("%d looks and %d worker turns", len(m.looks), len(m.turns))
	}
	if !strings.Contains(m.lead, "Still open") || !strings.Contains(m.lead, pastDays.Message) || !strings.Contains(m.read(t), "Reviewer → Lead: "+pastDays.Message) {
		t.Fatalf("the Lead doesn't know what is still open:\n%s\n%s", m.lead, m.read(t))
	}
}

func TestAReviewerThatFailsHoldsNothingUp(t *testing.T) {
	t.Parallel()
	m := newReviewedMilestone(t, func(int, string) (finding, error) { return finding{}, errors.New("fixture provider failed") })
	m.run(t)
	if len(m.turns) != 1 || !strings.Contains(m.lead, "nobody has tried this part") || strings.Contains(m.read(t), "Reviewer") {
		t.Fatalf("%d worker turns; the Lead was asked:\n%s", len(m.turns), m.lead)
	}
}

func TestASmallPartIsNotReviewed(t *testing.T) {
	t.Parallel()
	m := newReviewedMilestone(t, func(int, string) (finding, error) { return pastDays, nil })
	m.state.Plan.Parts[0].Narrow = true
	m.run(t)
	if len(m.reviewers) != 0 || len(m.turns) != 1 || strings.Contains(m.lead, "Reviewer") {
		t.Fatalf("reviewed on %q in %d worker turns", m.reviewers, len(m.turns))
	}
}

type countedSteer struct{ *atomic.Int32 }

func (c countedSteer) Steer(context.Context, string) error {
	c.Add(1)
	return nil
}

func TestWhoTriesSomethingIsAskedForTheAnswerBeforeTheTimeIsUp(t *testing.T) {
	t.Parallel()
	asked := func(ctx context.Context) int {
		turn := countedSteer{new(atomic.Int32)}
		stop := callTime(ctx, turn, nil)
		time.Sleep(100 * time.Millisecond)
		stop()
		return int(turn.Load())
	}
	soon, cancel := tryFor(t.Context(), lastCall+20*time.Millisecond)
	defer cancel()
	early, cancel := tryFor(t.Context(), tryLimit)
	defer cancel()
	picture, cancel := context.WithTimeout(t.Context(), pictureLimit)
	defer cancel()
	if soon, early, picture := asked(soon), asked(early), asked(picture); soon != 1 || early != 0 || picture != 0 {
		t.Fatalf("asked %d times when the time was up, %d times at the start, and %d times while a picture was made", soon, early, picture)
	}
}
