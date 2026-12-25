package project

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/store"
)

// startTurn is a Lead's start card with a first plan the app can run.
func startTurn(understood string) leadTurn {
	p, m := initialPlan()
	adding := "A reminder the day before."
	return leadTurn{Plan: &p, Start: &startProposal{
		Understood: understood, Adding: &adding, First: "The booking page.", Assuming: "One barber.", Brief: "Notes for later: " + understood,
		Requirements: []requirement{{ID: "r1", Text: "Book a slot"}, {ID: "r2", Text: "See the bookings"}},
		Milestones:   []milestone{m, {Number: 2, Title: "Reminders"}},
	}}
}

// waitingProject is a new project that the Shop just opened, and whose Lead
// answers its turns with answers.
func waitingProject(t *testing.T, answers ...any) (*Engine, *scriptedAgents, *projectState) {
	t.Helper()
	e, agents, _ := shop(t)
	agents.answers["intake"] = []any{newProject("Barber Booking")}
	agents.answers["lead"] = answers
	if err := e.intake(t.Context(), say(t, e, store.ShopID, "make a booking thing for my barbershop"), nil); err != nil {
		t.Fatal(err)
	}
	return e, agents, onlyState(t, e)
}

// leadReads has the Lead read a message, and the project take what it decided.
func leadReads(t *testing.T, e *Engine, s *projectState, text string) {
	t.Helper()
	say(t, e, s.ChannelID, text)
	handled(t, answerChat(t, e, s))
}

func handled(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// One card starts a project. It comes with the first plan, a correction in
// the chat replaces it, and nothing is built before Start is pressed on the
// newest one.
func TestAProjectWaitsForStartOnItsNewestCard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, s := waitingProject(t, startTurn("Customers book themselves."), startTurn("Customers book one of two barbers."))
	handled(t, e.execute(ctx, s))
	first := openCard(t, e, s.ChannelID)
	if q := first.Card.QuestionCard; q.Question != "Customers book themselves." || *q.Start != (store.StartCard{Adding: "A reminder the day before.", First: "The booking page.", Assuming: "One barber."}) ||
		len(q.Options) != 1 || q.Options[0].Label != "Start" {
		t.Fatalf("the card doesn't say what the Lead wrote: %+v", q)
	}
	if !strings.Contains(agents.inputs[1], "make a booking thing") && !strings.Contains(agents.inputs[1], "context.json") {
		t.Fatalf("the Lead didn't get the request: %s", agents.inputs[1])
	}
	if !e.parked(ctx, s) || !s.Starting || s.Plan.Revision != 1 {
		t.Fatalf("the project doesn't wait with its first plan: starting=%v plan=%+v", s.Starting, s.Plan)
	}

	leadReads(t, e, s, "we are two barbers")
	second := openCard(t, e, s.ChannelID)
	if second.ID == first.ID || second.Card.Question != "Customers book one of two barbers." {
		t.Fatalf("the correction gave no new card: %+v", second.Card.QuestionCard)
	}
	old, err := e.cfg.Store.Message(ctx, first.ID)
	if err != nil || !strings.HasPrefix(old.Card.Answered, "Replaced") {
		t.Fatalf("the old card doesn't say it was replaced: %+v %v", old.Card.QuestionCard, err)
	}
	if _, err := e.cfg.Store.QueueAnswer(ctx, first.ID, "late", "", startOption); err == nil {
		t.Fatal("the replaced card still takes Start")
	}

	handled(t, e.answerCard(ctx, s, replyOnCard(t, e, second, "", startOption)))
	noPending(t, e)
	if s = loadState(t, e, s.ChannelID); s.Starting || e.parked(ctx, s) || !strings.HasPrefix(s.Brief, "Notes for later: Customers book one of two barbers.") || !strings.Contains(s.Brief, "One barber.") || len(s.Roadmap) != 2 {
		t.Fatalf("Start didn't start the agreed plan: starting=%v brief=%q", s.Starting, s.Brief)
	}
}

// Start pressed while the Lead still reads a message starts what the Lead
// makes of that message, without another card.
func TestStartPressedWhileTheLeadReadsTakesTheNewerCard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, _, s := waitingProject(t, startTurn("Customers book themselves."))
	handled(t, e.execute(ctx, s))
	card := openCard(t, e, s.ChannelID)
	message := say(t, e, s.ChannelID, "we are two barbers")
	handled(t, e.answerCard(ctx, s, replyOnCard(t, e, card, "", startOption)))
	newer := startTurn("Customers book one of two barbers.")
	newer.Replies = []reply{{Text: "Two barbers it is."}}
	handled(t, e.applyChange(ctx, s, leadChange{revision: s.Plan.Revision, starting: true, out: newer}, leadSource{key: "talk", messages: []store.Message{message}}))
	noPending(t, e)
	if s = loadState(t, e, s.ChannelID); s.Starting || !strings.Contains(s.Brief, "one of two barbers") || !chatSays(t, e.cfg.Store, s, "Two barbers it is.") {
		t.Fatalf("the newer card isn't what started: starting=%v brief=%q", s.Starting, s.Brief)
	}
	if e.hasOpenQuestion(ctx, s) {
		t.Fatal("a card asks for Start again")
	}
}

// When the Lead isn't sure what is meant it asks first. An answer typed in
// the chat works like a pressed option, and the card takes the question's
// place.
func TestAnUnclearRequestIsAskedAboutBeforeTheCard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ask := leadTurn{Questions: []question{{Text: "What do you mean by faster?", Blocking: true, Options: []choice{
		{Label: "Loading time", Detail: "You wait before a page appears."}, {Label: "Too many steps", Detail: "Getting something done takes too long."}}}}}
	for _, typed := range []bool{true, false} {
		e, agents, s := waitingProject(t, ask, startTurn("Fewer steps."))
		handled(t, e.execute(ctx, s))
		card := openCard(t, e, s.ChannelID)
		if card.Card.Start != nil || len(card.Card.Options) != 2 || card.Card.Options[1].Detail != "Getting something done takes too long." || !e.parked(ctx, s) {
			t.Fatalf("the question doesn't offer its meanings: %+v", card.Card.QuestionCard)
		}
		if typed {
			leadReads(t, e, s, "too many steps")
		} else {
			replyOnCard(t, e, card, "", card.Card.Options[1].ID)
			handled(t, answerChat(t, e, s))
		}
		if !strings.Contains(strings.ToLower(agents.inputs[2]), "too many steps") {
			t.Fatalf("the Lead didn't get the answer: %s", agents.inputs[2])
		}
		if next := openCard(t, e, s.ChannelID); next.Card.Start == nil {
			t.Fatalf("no start card followed the answer: %+v", next.Card.QuestionCard)
		}
		noPending(t, e)
	}
}

// The customer can put a new project somewhere else on its card. A folder
// that is taken is refused and the project stays where it is.
func TestTheStartCardMovesANewProject(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	inChat := startTurn("Customers book themselves.")
	e, _, s := waitingProject(t, startTurn("Customers book themselves."), inChat)
	handled(t, e.execute(ctx, s))
	card, before := openCard(t, e, s.ChannelID), s.Repository.Folder
	taken, wanted, third := t.TempDir(), filepath.Join(filepath.Dir(before), "my-shop"), filepath.Join(filepath.Dir(before), "third")
	handled(t, e.answerCard(ctx, s, replyOnCard(t, e, card, taken, "folder")))
	if s.Repository.Folder != before {
		t.Fatalf("the project moved into a taken folder: %s", s.Repository.Folder)
	}
	handled(t, e.answerCard(ctx, s, replyOnCard(t, e, card, wanted, "folder")))
	inFolder := func(want, gone string) {
		t.Helper()
		folders, err := e.cfg.Store.ProjectFolders(ctx, s.ProjectID)
		if err != nil || folders[0].Path != want || loadState(t, e, s.ChannelID).Members[0].Repository.Folder != want {
			t.Fatalf("the project isn't in %s: %+v %v", want, folders, err)
		}
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("the empty folder %s is still there: %v", gone, err)
		}
	}
	inFolder(wanted, before)
	if openCard(t, e, s.ChannelID).ID != card.ID {
		t.Fatal("moving the project closed its card")
	}
	inChat.Start.Folder = &third
	leadReads(t, e, s, "put it in "+third)
	inFolder(third, wanted)
	noPending(t, e)
}

// For an imported project the Lead reads the folder itself, and the card
// says what is there. A card that was never posted, because the app stopped,
// is written again.
func TestAnImportedProjectIsReadBeforeItsCard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, root := shop(t)
	site := filepath.Join(root, "site")
	head := gittest.Repo(t, site, gittest.Files{"index.html": "<h1>Barber</h1>"})
	there := "A page with your opening hours."
	card := startTurn("Customers book themselves.")
	card.Start.Existing = &there
	agents.answers["intake"], agents.answers["lead"] = []any{newProject("Barber Site", site)}, []any{card}
	handled(t, e.intake(ctx, say(t, e, store.ShopID, "add booking to "+site), nil))
	s := onlyState(t, e)
	handled(t, e.execute(ctx, s))
	if opts := agents.opens[1]; !slices.Contains(opts.ReadRoots, site) || opts.WritableRoot != "" || !strings.Contains(agents.inputs[1], site) {
		t.Fatalf("the Lead can't read the project, or can change it: %+v", opts)
	}
	if got := openCard(t, e, s.ChannelID).Card.Start.Existing; got != there {
		t.Fatalf("the card doesn't say what is there: %q", got)
	}
	if gittest.Git(t, site, "rev-parse", "HEAD") != head || gittest.Git(t, site, "status", "--porcelain") != "" {
		t.Fatal("reading changed the customer's project")
	}
}

// After Start the Lead can still look things up in the project's folder when
// the customer asks about it.
func TestTheLeadReadsTheProjectForAnAnswerInTheChat(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, s := waitingProject(t, startTurn("Customers book themselves."), leadTurn{Replies: []reply{{Text: "Your notes say one barber."}}})
	handled(t, e.execute(ctx, s))
	handled(t, e.answerCard(ctx, s, replyOnCard(t, e, openCard(t, e, s.ChannelID), "", "start")))
	leadReads(t, e, s, "did you read the docs folder?")
	last := len(agents.opens) - 1
	if opts := agents.opens[last]; s.Starting || !slices.Contains(opts.ReadRoots, s.Repository.Folder) || opts.WritableRoot != "" || !strings.Contains(agents.inputs[last], s.Repository.Folder) {
		t.Fatalf("the Lead can't look in the project, or can change it: starting=%v %+v\n%s", s.Starting, opts, agents.inputs[last])
	}
}

// A provider limit while the card is written is a pause that ends by itself.
func TestAStartWaitsForTheProvidersReset(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, s := waitingProject(t, startTurn("Customers book themselves."))
	reset := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	e.cfg.Runner = limitedLead{reset: reset}
	handled(t, e.execute(ctx, s))
	if !s.until().Equal(reset) || !s.Starting {
		t.Fatalf("the limit isn't a pause until the reset: %+v", s.Wait)
	}
	s.Wait.Payload.Until = time.Now().Add(-time.Second)
	e.cfg.Runner = agents
	handled(t, e.execute(ctx, s)) // ends the pause
	handled(t, e.execute(ctx, s))
	if openCard(t, e, s.ChannelID).Card.Start == nil || s.Wait != nil {
		t.Fatalf("the card wasn't written after the reset: %+v", s.Wait)
	}
}

// The customer can say yes to the card in the chat. A question about it
// leaves it open, and no other agent can start the work.
func TestSayingYesInTheChatStartsTheWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, agents, s := waitingProject(t, startTurn("Customers book themselves."), leadTurn{Replies: []reply{{Text: "Yes, it works on a phone."}}})
	handled(t, e.execute(ctx, s))
	leadReads(t, e, s, "does it work on a phone?")
	card := openCard(t, e, s.ChannelID)
	yes := leadTurn{Answered: []string{card.ID}, Replies: []reply{{Text: "I'm starting."}}, Assumptions: []string{"Metric units."}}
	agents.answers["lead"] = []any{yes, yes}
	handled(t, e.cfg.Store.UpdateMember(ctx, store.Member{ID: testerID(s.ProjectID), ProjectID: s.ProjectID, Name: "Tester", Kind: "tester", State: "running"}))
	if _, _, err := e.say(ctx, store.ChatPost{ProjectID: s.ProjectID, From: testerID(s.ProjectID), To: "Lead", Text: "Start it."}); err != nil {
		t.Fatal(err)
	}
	handled(t, answerChat(t, e, s))
	if openCard(t, e, s.ChannelID).ID != card.ID || !s.Starting {
		t.Fatal("another agent started the work")
	}
	leadReads(t, e, s, "looks good, go ahead, in metric units")
	if !strings.Contains(agents.inputs[len(agents.inputs)-1], card.ID) || s.Starting || e.parked(ctx, s) || loadState(t, e, s.ChannelID).Starting {
		t.Fatal("the customer's yes didn't start the work")
	}
	if notes := loadState(t, e, s.ChannelID).Assumptions; !slices.Equal(notes, []string{"Metric units."}) {
		t.Fatalf("what they said with their yes is lost: %q", notes)
	}
	noPending(t, e)
}

// A question during the project holds only the work that depends on it.
func TestAQuestionHoldsOnlyTheWorkThatDependsOnIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	p, _ := initialPlan()
	freshRun(e, s, p.Parts...)
	handled(t, validateQuestions([]question{{Text: "Which colour?", Blocking: true, Parts: []string{"p-main"}}}, s.Plan))
	if validateQuestions([]question{{Text: "Which colour?", Blocking: true, Parts: []string{"p-gone"}}}, s.Plan) == nil {
		t.Fatal("a question may name a part that isn't in the plan")
	}
	handled(t, e.saveQuestions(ctx, s, []question{{Text: "Which colour?", Blocking: true, Parts: []string{"p-main"}}}, "test"))
	if held, all := e.heldParts(ctx, s); all || !slices.Equal(held, []string{"p-main"}) || e.parked(ctx, s) {
		t.Fatalf("the question holds more than its part: %v %v", held, all)
	}
	s.Completed["p-tests"] = partReceipt{ID: "p-tests"}
	if !e.parked(ctx, s) {
		t.Fatal("nothing else is left to do, so the project waits for the answer")
	}
	handled(t, e.runParts(ctx, s, "packet"))
	if len(s.Completed) != 1 {
		t.Fatal("the part ran before its answer")
	}
}

func TestADeliveredProjectShowsThatItWaitsForAnAnswer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	next, _ := initialPlan()
	next.Milestone, next.Revision = milestone{Number: 2, Title: "Put it online", TryIt: "Open it"}, s.Plan.Revision+1
	next.Parts = next.Parts[:1]
	next.Parts[0].ID, next.Parts[0].Dependencies = "p-online", nil
	s.Roadmap = append(s.Roadmap, next.Milestone)
	s.Delivery.Review.Done, s.Delivery.Review.Plan = false, &next
	handled(t, e.saveQuestions(ctx, s, []question{{Text: "Is $8 a month OK?", Blocking: true, Parts: []string{"p-online"}}}, "test"))
	handled(t, e.deliver(ctx, s))
	snapshot, err := e.cfg.Store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p := snapshot.Projects[0]; s.Plan.Milestone.Number != 2 || p.Status != "waiting" || p.StatusText != "Waiting for your answer" {
		t.Fatalf("the project shows %q, %q", p.Status, p.StatusText)
	}
}
