package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestPartThreadAndVerifiedDeliveryReplayAfterRestart(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "projection.sqlite3")
	st := openStore(t, database)
	defer func() { _ = st.Close() }()
	project, channel, err := st.CreateProject(ctx, OperatorID, ProjectInput{
		Name: "Recipe planner", Folder: filepath.Join(t.TempDir(), "project"),
	})
	if err != nil {
		t.Fatal(err)
	}
	partID := ProjectPartID(project.ID, 1, "week-grid")
	part := Part{
		ID: partID, ProjectID: project.ID, Title: "Week grid", Status: "queued", Milestone: 1,
		CheckCommand: "go test ./...", Requirements: []string{"R1: Show a week of recipes"}, MaxTries: 3,
	}
	plan := ProjectPlan{
		Revision: 1, Milestone: 1, Parts: []Part{part},
		Milestones: []Milestone{{Index: 1, Title: "Plan the week", State: "current"}},
	}
	if err := st.SaveProjectPlan(ctx, OperatorID, project.ID, plan); err != nil {
		t.Fatal(err)
	}
	part.Status, part.Try, part.Worker, part.Provider = "running", 1, "Worker", "codex"
	if err := st.UpdatePart(ctx, OperatorID, part); err != nil {
		t.Fatal(err)
	}
	live, err := st.Snapshot(ctx, OperatorID)
	if err != nil || len(live.Parts) != 1 || live.Parts[0].Status != "running" || len(live.Members) != 1 || live.Members[0].State != "running" || live.Members[0].Name != "Worker 1" || live.Members[0].Doing != "Week grid" {
		t.Fatalf("worker progress did not reach the live projection: %+v %v", live, err)
	}
	threadID := ""
	for _, candidate := range live.Channels {
		if candidate.Kind == "thread" && candidate.PartID == partID {
			threadID = candidate.ID
		}
	}
	if threadID == "" {
		t.Fatal("no durable thread channel")
	}
	if _, err := st.Send(ctx, OperatorID, SendInput{ChannelID: threadID, ClientID: "unsupported", Text: "This thread is read-only"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unrouted thread input was accepted: %v", err)
	}
	if err := st.SendPartMessage(ctx, OperatorID, PartMessageInput{
		ProjectID: project.ID, PartID: partID, ClientID: "report:1", Text: "Built the grid",
		Author: Author{ID: "worker:" + partID, Kind: "worker", Name: live.Members[0].Name, Provider: "codex"},
	}); err != nil {
		t.Fatal(err)
	}
	failedExit, successExit := 1, 0
	checks := []PartCheckInput{
		{ProjectID: project.ID, PartID: partID, Stage: "part", ReceiptID: "first-check",
			Check: CheckSummary{Command: "go test ./...", TreeID: "old-tree", ExitCode: &failedExit, OutputTail: "missing Monday"}},
		{ProjectID: project.ID, PartID: partID, Stage: "combined", ReceiptID: "combined-check",
			Check: CheckSummary{Command: "go test ./...", TreeID: "merged-tip", ExitCode: &successExit, Passed: true, MergeCommit: "merged-tip"}},
	}
	for _, check := range checks {
		if err := st.RecordPartCheck(ctx, OperatorID, check); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RecordPartCheck(ctx, OperatorID, checks[1]); err != nil {
		t.Fatal(err)
	}
	part.Status = "merged"
	if err := st.UpdatePart(ctx, OperatorID, part); err != nil {
		t.Fatal(err)
	}
	delivered, err := st.SaveDelivery(ctx, OperatorID, DeliveryInput{
		ProjectID: project.ID, ChannelID: channel.ID, RequesterID: OperatorID, Folder: project.Folder,
		Commit: "final-tip", Title: "Plan the week", Text: "Delivered the checked grid", Milestone: 1, Total: 1, Done: true,
		Check: &CheckSummary{Command: "go test ./...", TreeID: "final-tip", ExitCode: &successExit, Passed: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, database)
	if err := st.SaveProjectPlan(ctx, OperatorID, project.ID, plan); err != nil {
		t.Fatal(err)
	}

	snapshot, err := st.Snapshot(ctx, OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Parts) != 1 || snapshot.Parts[0].Status != "merged" || snapshot.Milestones[0].State != "done" || snapshot.Members[0].State != "offline" {
		t.Fatalf("projection regressed after restart: %+v", snapshot)
	}
	if thread := snapshot.Messages[threadID]; len(thread) != 3 || thread[0].Author.Kind != "worker" || thread[0].Author.Name != "Worker 1" ||
		thread[1].Card.PartCheckCard.OutputTail != "missing Monday" ||
		thread[2].Card.PartCheckCard.MergeCommit != "merged-tip" || thread[2].ThreadOf != partID {
		t.Fatalf("thread lost report, check proof, or idempotency: %+v", thread)
	}
	if messages := snapshot.Messages[channel.ID]; len(messages) != 4 || messages[0].Card.PlanCard.Parts[0].ID != partID ||
		messages[2].ProjectChannelID != threadID || messages[3].ID != delivered.ID ||
		messages[3].Card.DeliveryCard.Check.TreeID != delivered.Card.Commit {
		t.Fatalf("project lost its plan, thread link, or candidate check: %+v", messages)
	}
}

func TestWorkersKeepActiveNumbersAndReuseEndedNames(t *testing.T) {
	st := openStore(t, filepath.Join(t.TempDir(), "workers.sqlite3"))
	t.Cleanup(func() { _ = st.Close() })
	ctx := t.Context()
	project, _, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Two workers", Folder: filepath.Join(t.TempDir(), "project")})
	if err != nil {
		t.Fatal(err)
	}
	part := func(id, title string) Part {
		return Part{ID: ProjectPartID(project.ID, 1, id), ProjectID: project.ID, Title: title, Status: "queued", Milestone: 1}
	}
	a, b, c := part("alpha", "First task"), part("beta", "Second task"), part("gamma", "Third task")
	err = st.SaveProjectPlan(ctx, OperatorID, project.ID, ProjectPlan{
		Revision: 1, Milestone: 1, Milestones: []Milestone{{Index: 1, Title: "Work", State: "current"}}, Parts: []Part{a, b, c},
	})
	if err != nil {
		t.Fatal(err)
	}
	start := func(part Part, want string) {
		t.Helper()
		got, err := st.StartPartWorker(ctx, OperatorID, project.ID, part.ID, "codex", "fixture")
		if err != nil || got != want {
			t.Fatalf("worker name = %q, want %q (%v)", got, want, err)
		}
	}
	start(a, "Worker 1")
	start(b, "Worker 2")
	start(b, "Worker 2")
	if err := st.FinishPartWorker(ctx, OperatorID, project.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	start(c, "Worker 1")
	view, err := st.Snapshot(ctx, OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Members) != 3 {
		t.Fatalf("got %d worker identities, want 3", len(view.Members))
	}
	for _, member := range view.Members {
		switch member.ID {
		case "worker:" + a.ID:
			if member.State != "offline" || member.Name != "Worker 1" {
				t.Fatalf("first worker lost historical identity: %+v", member)
			}
		case "worker:" + b.ID:
			if member.State != "running" || member.Name != "Worker 2" || member.Doing != b.Title {
				t.Fatalf("second worker's name or task changed: %+v", member)
			}
		case "worker:" + c.ID:
			if member.State != "running" || member.Name != "Worker 1" || member.Doing != c.Title {
				t.Fatalf("reused worker number missing active task: %+v", member)
			}
		}
	}
}

func TestPlanAssumptionsUseSeparateMarkdownBullets(t *testing.T) {
	st := openStore(t, filepath.Join(t.TempDir(), "assumptions.sqlite3"))
	t.Cleanup(func() { _ = st.Close() })
	ctx := t.Context()
	project, channel, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Shop", Folder: filepath.Join(t.TempDir(), "project")})
	if err != nil {
		t.Fatal(err)
	}
	err = st.SaveProjectPlan(ctx, OperatorID, project.ID, ProjectPlan{
		Revision: 1, Milestone: 1, Milestones: []Milestone{{Index: 1, Title: "Start", State: "current"}},
		Assumptions: []string{"Use the selected folder.", "The two parts share one design."},
	})
	if err != nil {
		t.Fatal(err)
	}
	history, err := st.Messages(ctx, OperatorID, channel.ID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range history {
		if message.Pinned && message.Text == "Assumptions: - Use the selected folder.\n- The two parts share one design." {
			return
		}
	}
	t.Fatal("assumptions did not retain their punctuation in separate Markdown bullets")
}
