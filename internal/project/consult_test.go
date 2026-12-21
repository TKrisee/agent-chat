package project

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/contract/schemas"
	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

// snapshotReader answers like a provider and records what the answerer could
// read in its directory when the session opened.
type snapshotReader struct {
	policyFixtureRunner
	seen   []string
	onOpen func()
}

func (r *snapshotReader) Open(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	data, err := os.ReadFile(filepath.Join(opts.CWD, "refund.txt"))
	if err != nil {
		data = []byte("missing")
	}
	r.seen = append(r.seen, string(data))
	if r.onOpen != nil {
		r.onOpen()
	}
	return r.policyFixtureRunner.Open(ctx, opts)
}

func consultFixture(t *testing.T) (*Engine, *projectState, *snapshotReader, *workspace.Manager, workspace.Worktree) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "store.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	git, err := workspace.New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = git.Close() })
	repo, err := git.Create(ctx, filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	p, c, err := db.CreateProject(ctx, store.OperatorID, store.ProjectInput{Name: "Shop", Folder: repo.Folder})
	if err != nil {
		t.Fatal(err)
	}
	billing, err := git.Prepare(ctx, repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(billing.Path, "refund.txt"), []byte("reuse the refund id\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(billing.Path, "opaque.bin"), []byte("\x00binary-content-marker"), 0600); err != nil {
		t.Fatal(err)
	}

	schema, err := schemas.Files.ReadFile("Consult.json")
	if err != nil {
		t.Fatal(err)
	}
	backend := &snapshotReader{}
	backend.response = `{"answer":"Yes. Reuse the same refund ID; refund.txt says so.","finding":"not_a_review"}`
	e := &Engine{cfg: Config{Store: db, Runner: backend, Workspaces: git, ContextDir: root}, schemas: map[string][]byte{"Consult": schema}, consults: newConsultRegistry()}
	s := &projectState{ProjectID: p.ID, ChannelID: c.ID, RequesterID: store.OperatorID, Repository: repo,
		Plan: plan{Revision: 2, Milestone: milestone{Number: 1, Title: "Refunds"}, Parts: []partSpec{
			{ID: "checkout", Title: "Checkout", Goal: "Retry refunds"},
			{ID: "billing", Title: "Billing", Goal: "Issue refunds", Requirements: []string{"Never refund twice"}},
		}},
		Attempts: map[string]workspace.Worktree{"billing": billing}}
	return e, s, backend, git, billing
}

func TestWorkerConsultsAnotherPartFromAFrozenSnapshot(t *testing.T) {
	ctx := t.Context()
	e, s, backend, git, billing := consultFixture(t)
	asker := &consultAsker{projectID: s.ProjectID, partID: "checkout", title: "Checkout", partKey: store.ProjectPartID(s.ProjectID, 1, "checkout")}
	asker.set("codex", "gpt-fixture")
	e.consults.setAttempt(asker.partKey, 1)
	tools := e.consultTools(s, asker)
	if len(tools) != 1 || tools[0].Name != "consult" {
		t.Fatalf("a worker gets exactly the consult tool: %+v", tools)
	}
	args, _ := json.Marshal(consultInput{Part: "Billing", Question: "Can I retry the same refund ID after a timeout?"})
	reply, err := tools[0].Handle(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "Reuse the same refund ID") || !strings.Contains(reply, "with uncommitted edits") {
		t.Fatalf("unexpected reply: %s", reply)
	}
	if len(backend.seen) != 1 || backend.seen[0] != "missing" || !strings.Contains(backend.turns[0].Input, "+reuse the refund id") {
		t.Fatalf("answerer did not read the pending edit in its snapshot: %v", backend.seen)
	}
	prompt := backend.turns[0].Input
	files, patch := strings.Index(prompt, "Changed files"), strings.Index(prompt, "Frozen text patch")
	if files < 0 || patch <= files || !strings.Contains(prompt[files:patch], "refund.txt") ||
		!strings.Contains(prompt, "binary content omitted") || strings.Contains(prompt, "binary-content-marker") ||
		!strings.Contains(prompt, "what you cannot establish") {
		t.Fatal("missing bounded inventory, omission notice or binary exclusion")
	}

	opened := backend.opens[0]
	if opened.Role != "consult" || !opened.NoTools || opened.Effort != "low" || opened.WritableRoot != "" || opened.MCPProxy != nil || opened.AllowWeb {
		t.Fatalf("answerer is not a read-only low-effort reviewer: %+v", opened)
	}
	if _, err := os.Stat(opened.CWD); !os.IsNotExist(err) || len(s.Cleanup) != 0 {
		t.Fatalf("snapshot checkout was not removed: %v %v", err, s.Cleanup)
	}
	if staged, err := git.ChangedPaths(ctx, billing); err != nil || len(staged) != 2 {
		t.Fatalf("billing worker's checkout changed: %v %v", staged, err)
	}
	messages, err := e.cfg.Store.Messages(ctx, store.OperatorID, s.ChannelID, 0, 10)
	if err != nil || len(messages) != 1 || messages[0].Card == nil || messages[0].Card.Consult == nil {
		t.Fatalf("exchange not shown in the project channel: %+v %v", messages, err)
	}
	card := messages[0].Card.Consult
	if card.Status != "answered" || card.Asker.Name != "Checkout worker" || card.About.PartID != "billing" || card.Snapshot == nil || !card.Snapshot.PendingEdits || card.Answerer == nil {
		t.Fatalf("unexpected card: %+v", card)
	}

	again, err := tools[0].Handle(ctx, args)
	if err != nil || !strings.Contains(again, "already used") || len(backend.opens) != 1 {
		t.Fatalf("second request in the same attempt was answered: %s %v", again, err)
	}
	// A process restart creates a new in-memory registry, but the same
	// persisted attempt still cannot make a second request.
	recovered, err := e.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.consults = newConsultRegistry()
	e.consults.setAttempt(asker.partKey, 1)
	if reply, err := e.consult(ctx, recovered[s.ChannelID], asker, "consult", args); err != nil || !strings.Contains(reply, "already used") {
		t.Fatalf("restart repeated a consultation: %v %v", reply, err)
	}
	e.consults.setAttempt(asker.partKey, 2)
	self, _ := json.Marshal(consultInput{Part: "checkout", Question: "Mine?"})
	if _, err := tools[0].Handle(ctx, self); err == nil {
		t.Fatal("a worker consulted its own part")
	}
}

func TestLeadReviewIsUnavailableWithoutAnotherProvider(t *testing.T) {
	ctx := t.Context()
	e, s, backend, _, _ := consultFixture(t)
	e.cfg.CostPolicy = func(context.Context, string) (store.CostProfile, error) {
		return store.CostProfile{LeadModel: "codex:gpt-fixture", Models: []string{"codex:gpt-fixture"}, MaxEffort: "high", LeadEffort: "high"}, nil
	}
	asker := &consultAsker{lead: true, projectID: s.ProjectID}
	asker.set("codex", "gpt-fixture")
	e.consults.setLead(s)
	tools := e.consultTools(nil, asker)
	if len(tools) != 2 || tools[1].Name != "review" {
		t.Fatalf("the lead gets consult and review: %+v", tools)
	}
	args, _ := json.Marshal(consultInput{Part: "billing", Question: "Can a retry double-refund?"})
	reply, err := tools[1].Handle(ctx, args)
	if err != nil || !strings.Contains(reply, "Review unavailable") || len(backend.opens) != 0 {
		t.Fatalf("single-provider profile was overridden: %s %v", reply, err)
	}
	messages, err := e.cfg.Store.Messages(ctx, store.OperatorID, s.ChannelID, 0, 10)
	if err != nil || len(messages) != 1 || messages[0].Card.Consult.Status != "unavailable" {
		t.Fatalf("unavailable review not shown: %+v %v", messages, err)
	}

	e.cfg.CostPolicy = func(context.Context, string) (store.CostProfile, error) {
		return store.CostProfile{LeadModel: "codex:gpt-fixture", Models: []string{"codex:gpt-fixture", "claude:sonnet-fixture"}, MaxEffort: "high", LeadEffort: "medium"}, nil
	}
	if again, err := tools[1].Handle(ctx, args); err != nil || !strings.Contains(again, "already used") {
		t.Fatalf("unavailable request did not consume revision quota: %s %v", again, err)
	}
	s.Plan.Revision++
	backend.response = `{"answer":"Counterexample: a timeout followed by a retry with a new ID refunds twice.","finding":"counterexample"}`
	reply, err = tools[1].Handle(ctx, args)
	if err != nil || !strings.Contains(reply, "found a problem") || len(backend.opens) != 1 {
		t.Fatalf("review did not run: %s %v", reply, err)
	}
	opened := backend.opens[0]
	if opened.Provider != "claude" || opened.Model != "sonnet-fixture" || opened.Effort != "medium" {
		t.Fatalf("review did not use the other provider at the lead effort: %+v", opened)
	}
}

func TestAppToolsOpenTheProxyWithoutExternalServers(t *testing.T) {
	ctx := t.Context()
	e, s, backend, _, billing := consultFixture(t)
	proxy := mcpproxy.New(mcpproxy.Config{})
	defer proxy.Close()
	e.cfg.MCPProxy, e.cfg.MCPProxyURL = proxy, "http://127.0.0.1:8412/api/mcp/proxy"
	asker := &consultAsker{projectID: s.ProjectID, partID: "checkout", title: "Checkout"}
	channel, err := e.open(ctx, billing.Path, "worker", "", "", true, turnScope{ProjectID: s.ProjectID, mcpDirectory: billing.Path, mcpRecords: map[string]store.MCPRuntimeServer{}, appTools: e.consultTools(s, asker)})
	if err != nil {
		t.Fatal(err)
	}
	defer closeChannel(channel)
	if opened := backend.opens[len(backend.opens)-1]; opened.MCPProxy == nil || opened.MCPProxy.Token == "" {
		t.Fatal("worker with only app tools did not receive the app MCP endpoint")
	}
}

func TestConsultAdviceIsStaleAfterNewOperatorInput(t *testing.T) {
	ctx := t.Context()
	e, s, backend, _, _ := consultFixture(t)
	asker := &consultAsker{projectID: s.ProjectID, partID: "checkout", partKey: "checkout"}
	backend.onOpen = func() {
		if _, err := e.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{ClientID: "changed", ChannelID: s.ChannelID, Text: "Use a revised refund policy"}); err != nil {
			t.Fatal(err)
		}
	}
	args, _ := json.Marshal(consultInput{Part: "billing", Question: "What is the current policy?"})
	reply, err := e.consult(ctx, s, asker, "consult", args)
	if err != nil || !strings.Contains(reply, "do not act") || backend.calls != 1 {
		t.Fatalf("stale answer was usable: %q, %v", reply, err)
	}
}
