package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPartThreadAndVerifiedDeliveryReplayAfterRestart(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "projection.sqlite3")
	st := openStore(t, database)
	project, channel := newProject(t, st, "Recipe planner")
	partID := ProjectPartID(project.ID, 1, "week-grid")
	part := Part{
		ID: partID, ProjectID: project.ID, Title: "Week grid", Status: "queued", Milestone: 1,
		CheckCommand: "go test ./...", Requirements: []string{"R1: Show a week of recipes"},
	}
	plan := ProjectPlan{
		Revision: 1, Milestone: 1, Parts: []Part{part},
		Milestones: []Milestone{{Index: 1, Title: "Plan the week", State: "current"}},
	}
	if err := st.SaveProjectPlan(ctx, project.ID, plan); err != nil {
		t.Fatal(err)
	}
	part.Status, part.Worker, part.Provider = "running", "Worker", "codex"
	if err := st.UpdatePart(ctx, part); err != nil {
		t.Fatal(err)
	}
	live, err := st.Snapshot(ctx)
	workerAt := slices.IndexFunc(live.Members, func(m Member) bool { return m.ID == "worker:"+partID })
	if err != nil || len(live.Parts) != 1 || live.Parts[0].Status != "running" || len(live.Members) != 2 || workerAt < 0 {
		t.Fatalf("worker progress did not reach the live projection: %+v %v", live, err)
	}
	worker := live.Members[workerAt]
	if worker.State != "running" || worker.Name != "Worker 1" || worker.Doing != "Week grid" {
		t.Fatalf("unexpected worker projection: %+v", worker)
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
	if err := st.SendPartMessage(ctx, PartMessageInput{
		ProjectID: project.ID, PartID: partID, ClientID: "report:1", Text: "Built the grid",
		Author: Author{ID: "worker:" + partID, Kind: "worker", Name: worker.Name, Provider: "codex"},
	}); err != nil {
		t.Fatal(err)
	}
	failedExit, successExit := 1, 0
	checks := []PartCheckInput{
		{ProjectID: project.ID, PartID: partID,
			Check: CheckSummary{Command: "go test ./...", TreeID: "old-tree", ExitCode: &failedExit, OutputTail: "missing Monday"}},
		{ProjectID: project.ID, PartID: partID,
			Check: CheckSummary{Command: "go test ./...", TreeID: "merged-tip", ExitCode: &successExit, Passed: true}},
	}
	for _, check := range checks {
		if err := st.RecordPartCheck(ctx, check); err != nil {
			t.Fatal(err)
		}
	}
	part.Status = "merged"
	if err := st.UpdatePart(ctx, part); err != nil {
		t.Fatal(err)
	}
	delivered, err := st.SaveDelivery(ctx, DeliveryInput{
		ProjectID: project.ID, Commit: "final-tip", Title: "Plan the week", Text: "Delivered the checked grid", Milestone: 1, Total: 1, Done: true,
		Check: &CheckSummary{Command: "go test ./...", TreeID: "final-tip", ExitCode: &successExit, Passed: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, database)
	if err := st.SaveProjectPlan(ctx, project.ID, plan); err != nil {
		t.Fatal(err)
	}

	snapshot, err := st.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	workerAt = slices.IndexFunc(snapshot.Members, func(m Member) bool { return m.ID == worker.ID })
	if len(snapshot.Parts) != 1 || snapshot.Parts[0].Status != "merged" || snapshot.Milestones[0].State != "done" ||
		len(snapshot.Members) != 2 || workerAt < 0 || snapshot.Members[workerAt].State != "offline" {
		t.Fatalf("projection regressed after restart: %+v", snapshot)
	}
	if thread := snapshot.Messages[threadID]; len(thread) != 3 || thread[0].Author.Kind != "worker" || thread[0].Author.Name != "Worker 1" ||
		thread[1].Card.PartCheckCard.OutputTail != "missing Monday" ||
		thread[2].Card.PartCheckCard.TreeID != "merged-tip" || thread[2].ThreadOf != partID {
		t.Fatalf("thread lost its report or check proof: %+v", thread)
	}
	if messages := snapshot.Messages[channel.ID]; len(messages) != 2 || messages[0].Card.PlanCard.Parts[0].ID != partID ||
		messages[1].ID != delivered.ID ||
		messages[1].Card.DeliveryCard.Check.TreeID != delivered.Card.Commit {
		t.Fatalf("project lost its plan or candidate check: %+v", messages)
	}
}

func TestEveryPartHasItsNamedWorkerFromThePlan(t *testing.T) {
	st := newStore(t)
	ctx := t.Context()
	project, channel := newProject(t, st, "Two workers")
	part := func(id string) Part {
		return Part{ID: ProjectPartID(project.ID, 1, id), ProjectID: project.ID, Title: id, Status: "queued", Milestone: 1}
	}
	plan := func(revision int, keep []string, parts ...Part) map[string]Member {
		t.Helper()
		if err := st.SaveProjectPlan(ctx, project.ID, ProjectPlan{Revision: revision, Milestone: 1, Parts: parts, Keep: keep}); err != nil {
			t.Fatal(err)
		}
		view, err := st.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		members := map[string]Member{}
		for _, member := range view.Members {
			members[member.ID] = member
		}
		return members
	}
	a, b, c := part("alpha"), part("beta"), part("gamma")
	members := plan(1, nil, a, b)
	if first, second := members["worker:"+a.ID], members["worker:"+b.ID]; first.Name != "Worker 1" || first.State != "waiting" || first.Doing != "alpha" || second.Name != "Worker 2" {
		t.Fatalf("workers of a new plan: %+v", members)
	}
	running, err := st.SetPartWorker(ctx, project.ID, b.ID, true, "codex", "fixture", "high")
	if err != nil || running.Name != "Worker 2" || running.State != "running" || running.Model != "fixture" {
		t.Fatalf("running worker: %+v %v", running, err)
	}
	members = plan(2, []string{b.ID}, b, c)
	if dropped, kept, added := members["worker:"+a.ID], members["worker:"+b.ID], members["worker:"+c.ID]; dropped.State != "offline" || kept.Name != "Worker 2" || kept.State != "running" || kept.Effort != "high" || added.Name != "Worker 1" || added.State != "waiting" {
		t.Fatalf("workers after a new plan: %+v", members)
	}
	// The third changes nothing in this milestone, so no card says that it does.
	plan(3, []string{b.ID, c.ID}, b, c)
	view, err := st.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cards := slices.DeleteFunc(view.Messages[channel.ID], func(m Message) bool { return m.Card == nil })
	if len(cards) != 2 || cards[0].Kind != "plan" || !cards[1].Pinned || !slices.Equal(cards[1].Card.ReplanCard.Added, []string{"gamma"}) || !slices.Equal(cards[1].Card.ReplanCard.Cancelled, []string{"alpha"}) {
		t.Fatalf("plan cards: %+v", cards)
	}
}

// Estimates go by how long agents really worked, so a stop doesn't count.
func TestWorkTimesAddUpOnlyWhatRan(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	p, room, worker := chatRoomFixture(t, s)
	part := strings.TrimPrefix(worker, "worker:")
	plan := ProjectPlan{Revision: 2, Milestone: 1, Milestones: []Milestone{{Index: 1, Title: "First", State: "current"}, {Index: 2, Title: "Second", State: "next"}},
		Parts: []Part{{ID: part, ProjectID: p.ID, Title: "Build", Status: "running", Milestone: 1}}, Keep: []string{part}}
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	do(s.SaveProjectPlan(ctx, p.ID, plan))
	run := func(running bool) {
		t.Helper()
		_, err := s.SetPartWorker(ctx, p.ID, part, running, "claude", "worker-model", "high")
		do(err)
	}
	// pass lets the clocks that run go on for some minutes.
	pass := func(minutes int) {
		t.Helper()
		do(s.write(ctx, func(tx *sql.Tx) error {
			member, err := projectMember(ctx, tx, p.ID, worker)
			member.Since = member.Since.Add(-time.Duration(minutes) * time.Minute)
			milestone, milestoneErr := readRecord[Milestone](tx.QueryRowContext(ctx, "SELECT data FROM project_milestones WHERE number=1"))
			milestone.Since = milestone.Since.Add(-time.Duration(minutes) * time.Minute)
			data, _ := json.Marshal(milestone)
			_, updateErr := tx.ExecContext(ctx, "UPDATE project_milestones SET data=? WHERE number=1", data)
			return errors.Join(err, milestoneErr, updateErr, writeMember(ctx, tx, room.ID, member))
		}))
	}
	took := func(projectID string, milestone, build int) {
		t.Helper()
		times, err := s.WorkTimes(ctx, projectID)
		do(err)
		if len(times) != 1 || times[0].Project != "Project" || times[0].Milestone != "First" || times[0].Agents != 1 ||
			times[0].Minutes/2 != milestone/2 || times[0].Parts[0].Part != "Build" || times[0].Parts[0].Minutes/2 != build/2 {
			t.Fatalf("want %d minutes, %d for the part: %+v", milestone, build, times)
		}
	}
	run(true)
	pass(10)
	took(p.ID, 10, 10) // while it runs
	run(false)
	run(false) // a stopped worker isn't counted twice
	took(p.ID, 10, 10)
	run(true)
	pass(6)
	run(true) // with another model, in the same run
	run(false)
	took(p.ID, 16, 16)
	run(true)
	pass(600)
	do(s.ResetPresence(ctx)) // the app was closed since
	took(p.ID, 16, 16)
	plan.Revision, plan.Keep = 3, nil // planned anew
	do(s.SaveProjectPlan(ctx, p.ID, plan))
	run(true)
	pass(4)
	run(false)
	next, _ := newProject(t, s, "Next")
	took(next.ID, 20, 20) // another project's Lead sees it too
}
