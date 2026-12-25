package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// A plan part that needs a connector that is off stops before its worker
// starts and waits for the one card. Only it waits: the independent part and
// the part after it, in a later wave, run and settle while the card is open.
func TestPlanAccessNeedRunsIndependentPartsAndAsksOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	state.Delivery = nil
	state.Completed = map[string]partReceipt{}
	state.Attempts = make(map[string]workspace.Worktree)
	state.Allowance = 12
	e.cfg.WorkerLimit = 2
	e.slots = make(chan struct{}, 2)
	opens := 0
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": connectorFixture(&opens)}}
	db := e.cfg.Store
	if _, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"fixture": {Command: "never-launch-this-command"}}); err != nil {
		t.Fatal(err)
	}
	dependent, independent := state.Plan.Parts[0], state.Plan.Parts[1]
	dependent.Needs = []connectorNeed{{Server: "not-configured", Role: "lead"}, {Server: "fixture", Role: "worker"}}
	independent.Check.Command, independent.Narrow = "test -s independent.txt", true
	after := independent
	after.ID, after.Title, after.Dependencies = "p-after", "Build on the independent part", []string{independent.ID}
	state.Plan.Parts = []partSpec{dependent, independent, after}
	if err := e.projectPlan(ctx, state); err != nil {
		t.Fatal(err)
	}
	if err := e.runParts(ctx, state, "fixture context"); err != nil {
		t.Fatalf("a part's access need stopped the milestone: %v", err)
	}
	_, ranIndependent := state.Completed[independent.ID]
	_, ranAfter := state.Completed[after.ID]
	if !ranIndependent || !ranAfter || len(state.Completed) != 2 || opens != 2 {
		t.Fatalf("the parts without the need should run on: completed=%d opens=%d", len(state.Completed), opens)
	}
	if !state.Wait.asks() || !slices.Equal(state.Wait.Payload.Parts, []string{dependent.ID}) || !e.parked(ctx, state) {
		t.Fatalf("only the part that needs the connector should wait: %+v", state.Wait)
	}
	delete(state.Completed, after.ID) // as after a restart with work left
	if e.parked(ctx, state) {
		t.Fatal("the card holds a part that doesn't need it")
	}
	state.Completed[after.ID] = partReceipt{ID: after.ID}
	cards, err := db.OpenQuestions(ctx, state.ChannelID)
	if err != nil || len(cards) != 1 || !cards[0].Card.QuestionCard.Blocking || cards[0].Card.QuestionCard.Permission.Kind != "mcp" ||
		cards[0].Card.QuestionCard.Continuing != "Only the work that needs this waits for your answer." {
		t.Fatalf("wanted one access card: %d %v", len(cards), err)
	}
}

func TestEngineAccessCardAllowResumesAndDontAllowIsKept(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, filename := checkedDelivery(t)
	db := e.cfg.Store
	state.Delivery = nil
	state.Repairs = 2 // no lead turn in this fixture: a "no" pauses
	// The worker stopped with work in its copy, which waits for the answer.
	part := state.Plan.Parts[0].ID
	tree, err := e.cfg.Workspaces.Prepare(ctx, state.Repository, "")
	if err != nil {
		t.Fatal(err)
	}
	state.Attempts = map[string]workspace.Worktree{part: tree}
	gittest.Write(t, tree.Path, "in-progress.txt", "unsaved work")
	setRevision := func() {
		t.Helper()
		if err := db.SetProjectProgress(ctx, state.ProjectID, store.ProjectProgress{
			Status: "running", StatusText: "Running", Rev: state.Plan.Revision,
		}); err != nil {
			t.Fatal(err)
		}
	}
	setRevision()
	if _, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"fixture": {Command: "private-fixture-command"}}); err != nil {
		t.Fatal(err)
	}
	lookup := func() store.MCPPermissionServer {
		t.Helper()
		servers, err := db.MCPPermissionServers(ctx, state.ProjectID)
		if err != nil || len(servers) != 1 {
			t.Fatalf("one server required: count=%d err=%v", len(servers), err)
		}
		return servers[0]
	}
	server := lookup()
	cause := &accessNeed{access: "mcp", server: server.ID, role: "worker"}
	if got, err := e.pauseForPermission(ctx, state, cause, ""); err != nil || !got {
		t.Fatalf("a stated connector need did not ask: %v, %v", got, err)
	}
	cardID := state.Wait.CardID
	db, state = restart(t, e, filename, state.ChannelID)
	cards, err := db.OpenQuestions(ctx, state.ChannelID)
	if err != nil || len(cards) != 1 || cards[0].ID != cardID || !strings.Contains(cards[0].Text, "fixture") ||
		strings.Contains(cards[0].Text, "private-fixture-command") || lookup().Roles.Worker {
		t.Fatalf("expected a safe unanswered question after restart: count=%d err=%v", len(cards), err)
	}
	if _, err := db.QueueAnswer(ctx, cardID, "free-text", "yes", ""); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("a typed reply could grant access: %v", err)
	}
	answer, err := db.QueueAnswer(ctx, cardID, "not-now", "", "decline_permission")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.answerCard(ctx, state, answer); err != nil || !e.parked(ctx, state) || lookup().Roles.Worker || state.Wait.asks() {
		t.Fatalf("decline altered permission or unpaused work: %v", err)
	}
	state.resume() // an explicit Resume retries under the same permissions
	if got, err := e.pauseForPermission(ctx, state, cause, ""); err != nil || !got || !e.parked(ctx, state) || state.Wait.asks() {
		t.Fatalf("a repeated need must reuse the answer: %v, %v", got, err)
	}
	cards, err = db.OpenQuestions(ctx, state.ChannelID)
	if err != nil || len(cards) != 0 {
		t.Fatalf("declined grant was requested again: count=%d err=%v", len(cards), err)
	}
	state.Plan.Milestone.Number++
	state.Plan.Revision++
	setRevision()
	if got, err := e.pauseForPermission(ctx, state, cause, ""); err != nil || !got || !state.Wait.asks() {
		t.Fatalf("a later milestone could not request permission: %v, %v", got, err)
	}
	answer, err = db.QueueAnswer(ctx, state.Wait.CardID, "enable", "", "allow_permission")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.answerCard(ctx, state, answer); err != nil {
		t.Fatal(err)
	}
	if current := lookup(); !current.Roles.Worker || current.Roles.Lead || e.parked(ctx, state) || state.Wait.asks() {
		t.Fatal("Allow did not resume with only the requested worker grant")
	}
	if data, err := os.ReadFile(filepath.Join(tree.Path, "in-progress.txt")); err != nil || string(data) != "unsaved work" || state.Attempts[part].Path != tree.Path {
		t.Fatalf("the worker doesn't go on in its copy with its unsaved work: %v", err)
	}
}

func TestAccessCardOnlyForConcreteNeeds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	for cause, kind := range map[*accessNeed]string{{access: "outside_sandbox"}: "workerCommandsOutsideSandbox", {access: "push"}: "push",
		{access: "home_folder"}: "useHomeFolder"} {
		wait, err := e.accessWait(ctx, state, cause)
		if err != nil || wait == nil || wait.Payload.Grant.Kind != kind || wait.Payload.Grant.ProjectID != state.ProjectID {
			t.Fatalf("%v did not offer %s: %+v %v", cause, kind, wait, err)
		}
	}
	need := &accessNeed{access: "mcp", role: "worker"}
	if wait, err := e.accessWait(ctx, state, need); err != nil || wait != nil {
		t.Fatalf("a connector need without a server got a card: %v %v", wait, err)
	}
	db := e.cfg.Store
	if _, err := db.SaveMCPServers(ctx, "", map[string]store.MCPEdit{"fixture": {Command: "synthetic-tool"}}); err != nil {
		t.Fatal(err)
	}
	servers, err := db.MCPPermissionServers(ctx, state.ProjectID)
	if err != nil || len(servers) != 1 {
		t.Fatalf("expected one test server: %d %v", len(servers), err)
	}
	need.server = servers[0].ID
	if wait, err := e.accessWait(ctx, state, need); err != nil || wait == nil {
		t.Fatalf("a disabled server did not get a card: %v %v", wait, err)
	}
	if _, err := db.UpdateProjectSettings(ctx, state.ProjectID, nil, map[string]store.MCPRoles{servers[0].ID: {Worker: true}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if wait, err := e.accessWait(ctx, state, need); err != nil || wait != nil {
		t.Fatalf("an enabled server was offered again: %v %v", wait, err)
	}
}

// A grant made in Project settings while the plan waits on its card wakes
// the parked plan: no message, engine submission or explicit Resume.
func TestManualGrantWakesParkedPlan(t *testing.T) {
	t.Parallel()
	e, s, _ := checkedDelivery(t)
	ctx := t.Context()
	db := e.cfg.Store
	s.Delivery = nil
	s.Plan.Parts = s.Plan.Parts[:1]
	s.Plan.Parts[0].AccessNeeds = []accessRequest{{Access: "home_folder", What: "your Unity licence"}}
	s.Attempts = make(map[string]workspace.Worktree)
	s.Completed = map[string]partReceipt{}
	s.Allowance = 10
	e.cfg.WorkerLimit = 1
	e.slots = make(chan struct{}, 1)
	started := make(chan string, 1)
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": removalFixture(started)}}
	if err := e.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	idle := make(chan struct{}, 1)
	e.cfg.WorkActivity = func(active bool) {
		if !active {
			select {
			case idle <- struct{}{}:
			default:
			}
		}
	}
	ctx = runEngine(t, e)
	select {
	case <-idle:
	case <-started:
		t.Fatal("worker started before approval")
	case <-ctx.Done():
		t.Fatal("engine did not park")
	}
	if parked := loadState(t, e, s.ChannelID); !e.parked(ctx, parked) || !parked.Wait.asks() {
		t.Fatalf("plan did not park: %+v", parked.Wait)
	}
	cards, err := db.OpenQuestions(ctx, s.ChannelID)
	if err != nil || len(cards) != 1 || cards[0].Card.Permission == nil || cards[0].Card.Question != "This project needs your Unity licence. Allow it?" {
		t.Fatalf("expected one access card in the Lead's plain words: %+v %v", cards, err)
	}
	on := true
	if _, err := db.UpdateProjectSettings(ctx, s.ProjectID, nil, nil, &on, nil, nil); err != nil {
		t.Fatal(err)
	}
	if card, err := db.Message(ctx, cards[0].ID); err != nil || !card.Card.PermissionGranted {
		t.Fatalf("manual grant did not resolve the card: %v", err)
	}
	select {
	case <-started:
	case <-idle:
		t.Fatal("scheduler woke but did not dispatch the worker")
	case <-ctx.Done():
		t.Fatal("settings change did not wake the parked project")
	}
}

// connectorFixture is a worker that writes independent.txt, runs its check
// and reports done. opens counts the sessions the app opened.
func connectorFixture(opens *int) scriptedRunner {
	return func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		*opens++
		run := *opens // each run writes its own content, so a later part changes the file
		return scriptedChannel(func(ctx context.Context, _ runner.TurnOptions) (*runner.Turn, error) {
			return connectorFixtureTurn(ctx, opts.CWD, run)
		}), nil
	}
}

// connectorFixtureTurn is one connector fixture worker turn in root.
func connectorFixtureTurn(ctx context.Context, root string, run int) (*runner.Turn, error) {
	if err := os.WriteFile(filepath.Join(root, "independent.txt"), []byte(fmt.Sprintf("checked fixture %d\n", run)), 0600); err != nil {
		return nil, err
	}
	if err := callRunCheck(ctx); err != nil {
		return nil, err
	}
	return jsonTurn(workerReport{Status: "done", Summary: "Independent part done."})
}

// An Allow whose setting is turned off again in the same milestone does not
// count for the next need: a new card asks, and the project waits for it.
func TestAllowTurnedOffAgainAsksWithANewCard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	db := e.cfg.Store
	state.Delivery = nil
	need := &accessNeed{access: "home_folder"}
	if asked, err := e.pauseForPermission(ctx, state, need, ""); err != nil || !asked {
		t.Fatalf("the need did not ask: %v %v", asked, err)
	}
	first := state.Wait.CardID
	answer, err := db.QueueAnswer(ctx, first, "allow", "", "allow_permission")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.answerCard(ctx, state, answer); err != nil || state.Wait.asks() || e.parked(ctx, state) {
		t.Fatalf("Allow did not resume: %v", err)
	}
	off := false
	if _, err := db.UpdateProjectSettings(ctx, state.ProjectID, nil, nil, &off, nil, nil); err != nil {
		t.Fatal(err)
	}
	if asked, err := e.pauseForPermission(ctx, state, need, ""); err != nil || !asked {
		t.Fatalf("the need after turning the setting off did not ask: %v %v", asked, err)
	}
	cards, err := db.OpenQuestions(ctx, state.ChannelID)
	if err != nil || len(cards) != 1 || cards[0].ID == first || !state.Wait.asks() || state.Wait.CardID != cards[0].ID || !e.parked(ctx, state) {
		t.Fatalf("wanted a new open card and a parked project: cards=%d err=%v wait=%+v", len(cards), err, state.Wait)
	}
}

// Pushing turned off while the worker runs: the checked change is prepared
// without the network, the milestone asks on the push card at delivery,
// and after Deny it is delivered locally on its branch, nothing
// is pushed, and the run goes on.
func TestPushTurnedOffWhileTheWorkerRunsDeliversLocally(t *testing.T) {
	t.Parallel()
	var bare string
	p := newAnyRemoteProject(t, true, func(root string) string {
		sshRemote(t, root, filepath.Join(root, "project"), "team/app.git")
		bare = filepath.Join(root, "team/app.git")
		return "ssh://git@host.example/team/app.git"
	})
	ctx := t.Context()
	off := false
	// Pushing is turned off when the worker's session opens, after the
	// milestone started on a branch to push.
	turnOff := scriptedRunner(func(session context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		if opts.Role == "worker" {
			if _, err := p.db.UpdateSettingsWithCatalog(ctx, store.SettingsPatch{AllowPush: &off}, nil); err != nil {
				t.Error(err)
			}
		}
		return p.fake.Open(session, opts)
	})
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": turnOff}}
	if err := p.engine.execute(ctx, p.state); err != nil {
		t.Fatal(err)
	}
	wait := p.state.Wait
	if p.state.Delivery == nil || wait == nil || wait.Payload.Grant.Kind != "push" || wait.CardID == "" {
		t.Fatalf("wanted the push card during delivery: delivery=%v wait=%+v", p.state.Delivery != nil, wait)
	}
	answer, err := p.db.QueueAnswer(ctx, wait.CardID, "no", "", "decline_permission")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.engine.answerCard(ctx, p.state, answer); err != nil || p.engine.parked(ctx, p.state) {
		t.Fatalf("Deny stopped the run: %v wait=%+v", err, p.state.Wait)
	}
	if err := p.engine.execute(ctx, p.state); err != nil {
		t.Fatal(err)
	}
	if !p.state.Done || p.state.Delivery != nil || p.engine.parked(ctx, p.state) {
		t.Fatalf("the milestone was not delivered locally: done=%v wait=%+v", p.state.Done, p.state.Wait)
	}
	if local := gittest.Git(t, p.folder, "branch", "--list", "milestone/m1"); local == "" {
		t.Fatal("the milestone branch was not delivered locally")
	}
	if remote := gittest.Git(t, bare, "branch", "--list", "milestone/*"); remote != "" {
		t.Fatalf("a declined push was pushed: %s", remote)
	}
	if cards, err := p.db.OpenQuestions(ctx, p.state.ChannelID); err != nil || len(cards) != 0 {
		t.Fatalf("the declined push asked again: %d %v", len(cards), err)
	}
	if !slices.ContainsFunc(p.state.Assumptions, func(a string) bool { return strings.Contains(a, "Deny") }) {
		t.Fatalf("the Lead was not told about the no: %q", p.state.Assumptions)
	}
}

// A Deny on pushing that is asked again in the same milestone, now
// during the delivery, delivers locally as well instead of pausing.
func TestReusedPushDeclineDuringDeliveryDeliversLocally(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	db := e.cfg.Store
	delivery := state.Delivery
	if delivery == nil || delivery.Review.Review == nil {
		t.Fatal("fixture has no reviewed delivery")
	}
	push := true
	delivery.Review.Review.Push = &push
	state.Delivery = nil
	need := &accessNeed{access: "push"}
	if asked, err := e.pauseForPermission(ctx, state, need, ""); err != nil || !asked {
		t.Fatalf("the push need did not ask: %v %v", asked, err)
	}
	card := state.Wait.CardID
	answer, err := db.QueueAnswer(ctx, card, "no", "", "decline_permission")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ResolveQuestion(ctx, card, answer.ID); err != nil {
		t.Fatal(err)
	}
	state.Wait, state.Delivery = nil, delivery
	if asked, err := e.pauseForPermission(ctx, state, need, ""); err != nil || !asked {
		t.Fatalf("the push need during delivery did not settle: %v %v", asked, err)
	}
	if state.Wait.asks() || e.parked(ctx, state) || delivery.Review.Review.Push == nil || *delivery.Review.Review.Push {
		t.Fatalf("the reused no did not deliver locally: wait=%+v", state.Wait)
	}
}

// When something else fails for good, the whole project waits for the open
// card, and its answer lets the work go on: the failure isn't the loop's.
func TestAFailureBesideAnOpenCardWaitsForItsAnswer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	p, _ := initialPlan()
	freshRun(e, s, p.Parts...)
	handled(t, e.projectPlan(ctx, s))
	if asked, err := e.pauseForPermission(ctx, s, &accessNeed{access: "outside_sandbox", what: "your 3D program"}, "p-main"); err != nil || !asked {
		t.Fatalf("no card: %v", err)
	}
	if e.parked(ctx, s) {
		t.Fatal("the other part doesn't need the card")
	}
	handled(t, e.pauseOnFailure(ctx, s, errors.New("the page stays empty")))
	if !e.parked(ctx, s) {
		t.Fatal("the failed work would run again at once")
	}
	answerCard(t, e, s, openCard(t, e, s.ChannelID), "allow_permission")
	if e.parked(ctx, s) {
		t.Fatal("Allow didn't let the work go on")
	}
}

// A new plan without the parts that wait for an access card closes the card.
func TestANewPlanClosesTheCardItDoesNotNeed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	p, _ := initialPlan()
	freshRun(e, s, p.Parts...)
	handled(t, e.projectPlan(ctx, s))
	need := &accessNeed{access: "outside_sandbox", what: "your 3D program"}
	s.Control = "pause" // the need is asked about then too
	if asked, err := e.pauseForPermission(ctx, s, need, "p-main"); err != nil || !asked {
		t.Fatalf("no card: %v", err)
	}
	s.Control = ""
	handled(t, e.save(ctx, s))
	card := openCard(t, e, s.ChannelID)
	// The Lead answers for the worker that waits, and the other one itself.
	for part, waits := range map[string]bool{"p-main": true, "p-tests": false} {
		worker := workerID(s.partID(part))
		message := store.Message{Author: store.Author{Kind: "operator"}, TargetMemberID: worker}
		if to := loadState(t, e, s.ChannelID).addressee(message); (to == leadID(s.ProjectID)) != waits {
			t.Fatalf("a message for the worker of %s goes to %s", part, to)
		}
	}
	questions := map[string]string{}
	for _, part := range []string{"p-main", "p-tests"} {
		question, _, err := e.say(ctx, store.ChatPost{ProjectID: s.ProjectID, From: workerID(s.partID(part)), Text: "Is this door right?", Ask: []string{"Looks good"}})
		handled(t, err)
		questions[part] = question.ID
	}
	next := s.Plan
	next.Parts = slices.Clone(next.Parts)
	prior := next.Revision
	next.Revision, next.BasedOn, next.Parts[0].ID = prior+1, &prior, "p-without"
	next.Changes = planChanges{Keep: []string{"p-tests"}, Cancel: []string{"p-main"}}
	handled(t, e.applyLead(ctx, s, leadTurn{Plan: &next}, leadSource{key: "test"}))
	closed, err := e.cfg.Store.Message(ctx, card.ID)
	if err != nil || closed.Card.Answered == "" || s.Wait != nil || e.parked(ctx, s) {
		t.Fatalf("the card still holds the project: %+v %+v %v", closed.Card.QuestionCard, s.Wait, err)
	}
	for part, id := range questions {
		if question, err := e.cfg.Store.Message(ctx, id); err != nil || (question.Card.Answered != "") != (part == "p-main") {
			t.Fatalf("the question of the worker of %s: %+v %v", part, question.Card.QuestionCard, err)
		}
	}
	handled(t, e.cfg.Store.CloseQuestion(ctx, questions["p-tests"], "Yes."))
	// Work that needs it after all asks again.
	if asked, err := e.pauseForPermission(ctx, s, need, "p-without"); err != nil || !asked || openCard(t, e, s.ChannelID).ID == card.ID {
		t.Fatalf("the need wasn't asked again: %v", err)
	}
}
