package project

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

// /status and the question commands get one Lead turn that reads the project
// and its chat and changes nothing.
func TestAQuestionCommandGetsOneAnswer(t *testing.T) {
	t.Parallel()
	for _, skill := range []string{"status", "teach"} {
		engine, state, _ := checkedDelivery(t)
		ctx := t.Context()
		engine.cfg.Skills = seedSkills(t)
		part, _ := runningWorker(t, engine, state, "", "")
		db := engine.cfg.Store
		if _, err := db.SaveQuestion(ctx, store.QuestionInput{
			ChannelID: state.ChannelID, ClientID: "open", Question: "Which output format should we use?", Blocking: true,
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetProjectProgress(ctx, state.ProjectID, store.ProjectProgress{Status: "paused", StatusText: "Paused by you"}); err != nil {
			t.Fatal(err)
		}
		asked, err := db.Send(ctx, store.SendInput{ClientID: skill, ChannelID: state.ChannelID, Skill: skill, TargetMemberID: "worker:" + part})
		if err != nil {
			t.Fatal(err)
		}
		backend := &policyFixtureRunner{response: `{"answer":"We wait for the output format."}`}
		engine.cfg.Runner = backend
		state.Control, state.Turns = "pause", 2
		if err := engine.answerOnce(ctx, state, asked); err != nil {
			t.Fatal(err)
		}
		if backend.calls != 1 || backend.opens[0].Role != "lead" || !backend.opens[0].ReplyOnly || backend.opens[0].WritableRoot != "" ||
			state.Control != "pause" || state.Turns != 2 {
			t.Fatalf("/%s wasn't one read-only Lead turn", skill)
		}
		if prompt := backend.turns[0].Input; !strings.Contains(prompt, "Which output format should we use?") || !strings.Contains(prompt, "Paused by you") || !strings.Contains(prompt, "no subagents") {
			t.Fatalf("/%s misses the open question, the status or its limits: %s", skill, prompt)
		}
		messages, err := db.FilterMessages(ctx, state.ChannelID, "", false, 0, 20)
		if err != nil || !slices.ContainsFunc(messages, func(m store.Message) bool {
			return m.Author.Kind == "lead" && m.Text == "We wait for the output format." && m.ReplyTo != nil && m.ReplyTo.Excerpt == "/"+skill
		}) {
			t.Fatalf("/%s has no answer: %v", skill, err)
		}
		if pending, err := db.PendingProjectInputs(ctx); err != nil || len(pending) != 0 {
			t.Fatalf("/%s still waits: %v", skill, err)
		}
	}
}

// The Lead looks through the chat's files and sends the download, which is the
// whole answer. The project's work doesn't notice.
func TestApprovedIsAnsweredWithTheDownload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s := importedProject(t, nil, nil)
	e.cfg.Skills = seedSkills(t)
	db := e.cfg.Store
	file, err := store.NewWorkerAttachment("door.png", imageFixturePNG(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.say(ctx, store.ChatPost{ProjectID: s.ProjectID, From: leadID(s.ProjectID), Text: "The door", Files: []store.WorkerAttachment{file}}); err != nil {
		t.Fatal(err)
	}
	asked, err := db.Send(ctx, store.SendInput{ClientID: "approved", ChannelID: s.ChannelID, Skill: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.Runner = scriptedRunner(func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		return scriptedChannel(func(ctx context.Context, _ runner.TurnOptions) (*runner.Turn, error) {
			log, err := useTool(ctx, opts, "read_chat", map[string]any{"files": true})
			if err != nil {
				return nil, err
			}
			_, path, _ := strings.Cut(log, "[attached: ")
			path, _, _ = strings.Cut(path, "]")
			if _, err := useTool(ctx, opts, "send_collection", map[string]any{"text": "What you approved.", "files": []any{map[string]any{"path": path, "name": "The front door"}}}); err != nil {
				return nil, err
			}
			return jsonTurn(map[string]string{"answer": ""})
		}), nil
	})
	if err := e.answerOnce(ctx, s, asked); err != nil {
		t.Fatal(err)
	}
	messages, err := db.FilterMessages(ctx, s.ChannelID, "", false, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if last := messages[len(messages)-1]; last.Text != "What you approved." || len(last.Collection) != 1 || last.Collection[0].Name != "The front door.png" {
		t.Fatalf("no download in the chat: %+v", last)
	}
	// Without a download, silence isn't an answer.
	e.cfg.Runner = &policyFixtureRunner{response: `{"answer":""}`}
	if asked, err = db.Send(ctx, store.SendInput{ClientID: "again", ChannelID: s.ChannelID, Skill: "approved"}); err != nil {
		t.Fatal(err)
	}
	if err := e.answerOnce(ctx, s, asked); err != nil {
		t.Fatal(err)
	}
	if messages, err = db.FilterMessages(ctx, s.ChannelID, "", false, 0, 20); err != nil || messages[len(messages)-1].Author.Kind != "app" {
		t.Fatalf("the customer isn't told that nothing came: %+v %v", messages[len(messages)-1], err)
	}
	if pending, err := db.PendingProjectInputs(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("/approved still waits: %v %v", pending, err)
	}
}

// A worker the customer tags answers /status itself, in the turn it runs.
func TestATaggedRunningWorkerAnswersStatusItself(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	f.cfg.Skills = seedSkills(t)
	runEngine(t, f.Engine)
	f.waitFor("the worker", func() bool { return f.workers["p-main"] != "" })
	turn := &recordedSteer{}
	defer f.listen(&seat{member: f.worker("p-main"), channelID: f.state.ChannelID}, turn)()
	status, err := f.cfg.Store.Send(t.Context(), store.SendInput{ClientID: "status", ChannelID: f.state.ChannelID, Skill: "status", TargetMemberID: f.worker("p-main")})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Submit(t.Context(), status); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the worker to get the question", func() bool { return len(f.waiting()) == 0 })
	if len(turn.inputs) != 1 || !strings.Contains(turn.inputs[0], `skill "status"`) {
		t.Fatalf("the worker heard %q", turn.inputs)
	}
}

// /correct is ordinary work: sent on its own to a finished project, it starts
// a new milestone from a Lead turn with the same access as any other.
func TestCorrectStartsAnOrdinaryMilestone(t *testing.T) {
	t.Parallel()
	engine, state, _ := checkedDelivery(t)
	ctx := t.Context()
	engine.cfg.Skills = seedSkills(t)
	engine.leads, engine.leadMCP = map[string]runner.Channel{}, map[string]string{}
	state.Delivery, state.Done, state.Allowance = nil, true, 10
	_, err := engine.cfg.Store.Send(ctx, store.SendInput{ClientID: "correct", ChannelID: state.ChannelID, Skill: "correct"})
	if err != nil {
		t.Fatal(err)
	}
	number, request := len(state.Roadmap)+1, "r-guard"
	target := milestone{Number: number, Title: "Guard", TryIt: "run the check", Requirements: []string{request}}
	response, err := json.Marshal(leadTurn{Roadmap: &roadmapChange{Requirements: []requirement{{ID: request, Text: "The mistake can't come back."}}, Milestones: []milestone{target}}, Plan: &plan{
		Revision: state.Plan.Revision + 1, BasedOn: &state.Plan.Revision,
		Milestone: target,
		Parts:     []partSpec{{ID: "p-guard", Title: "Guard", Goal: "Check for the mistake", Requirements: []string{request}, Skills: []string{"correct"}, Check: checkSpec{Command: "go test ./...", Timeout: 30}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	backend := &policyFixtureRunner{response: string(response)}
	engine.cfg.Runner = backend
	if err := answerChat(t, engine, state); err != nil {
		t.Fatal(err)
	}
	if !backend.opens[0].AllowWeb {
		t.Fatal("a /correct turn has no web access")
	}
	if state.Done || state.Plan.Milestone.Number != number || len(state.Roadmap) != number ||
		state.Requirements[len(state.Requirements)-1].Text == "" {
		t.Fatalf("/correct did not start a new milestone: %+v", state.Plan)
	}
}
