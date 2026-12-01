package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

// A PO can build a team, run independent work, and receive the parent back
// only after both reviewed children complete.
func TestPOTeamBacklogRoundTrip(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	if _, err := s.userMessage(context.Background(), newID(), root, "", "Create a project to review approved art and map sources.", "", nil); err != nil {
		t.Fatal(err)
	}
	rootJob, err := s.claim(nil)
	if err != nil || rootJob == nil || rootJob.Kind != "operator_message" {
		t.Fatalf("root %+v: %v", rootJob, err)
	}
	if err := s.complete(*rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "alpha", Title: "Review approved sources", Body: "Review approved art and map sources."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	workspaceRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)", workspaceRoot); err != nil {
		t.Fatal(err)
	}
	assignmentJob, err := s.claim(nil)
	if err != nil || assignmentJob == nil || assignmentJob.Kind != "assignment" {
		t.Fatalf("assignment %+v: %v", assignmentJob, err)
	}
	parent := assignmentJob.Task
	assignment := *assignmentJob
	actions := []runtimeapi.Action{
		{Type: "create_worker", Title: "Character-Art"},
		{Type: "create_worker", Title: "World"},
		{Type: "queue_work_item", Title: "art", Body: "Inspect the approved art.", Recipient: "Character-Art"},
	}
	if err := s.complete(assignment, runtimeapi.Result{Actions: actions}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	initial, err := s.claim(nil)
	if err != nil || initial == nil {
		t.Fatalf("initial claim %+v: %v", initial, err)
	}
	other, err := s.claim(map[string]bool{initial.Agent: true})
	if err != nil || other == nil {
		t.Fatalf("second claim %+v: %v", other, err)
	}
	first, planningJob := initial, other
	if initial.Kind == "po_followup" {
		first, planningJob = other, initial
	}
	if first.Kind != "work" || planningJob.Kind != "po_followup" {
		t.Fatalf("expected work and planning, got %s and %s", first.Kind, planningJob.Kind)
	}
	if err := s.prepareScratch(first.ID); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(s.dir, "scratch", first.ID)
	if err := os.WriteFile(filepath.Join(scratch, "temporary"), []byte("scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	retained := filepath.Join(t.TempDir(), "retained")
	if err := os.WriteFile(retained, []byte("evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(retained, filepath.Join(scratch, "outside")); err != nil && !os.IsPermission(err) {
		t.Fatal(err)
	}
	if err := s.cleanupOneScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatalf("scratch removed before work acceptance: %v", err)
	}
	planning := *planningJob
	if err := s.complete(planning, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Title: "map", Body: "Inspect the approved map.", Recipient: "World"}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	next, err := s.claim(map[string]bool{first.Agent: true})
	if err != nil || next == nil {
		t.Fatalf("next claim %+v: %v", next, err)
	}
	last, err := s.claim(map[string]bool{first.Agent: true, next.Agent: true})
	if err != nil || last == nil {
		t.Fatalf("last claim %+v: %v", last, err)
	}
	second, waitJob := next, last
	if next.Kind == "po_followup" {
		second, waitJob = last, next
	}
	if second.Kind != "work" || waitJob.Kind != "po_followup" {
		t.Fatalf("expected second work and wait, got %s and %s", second.Kind, waitJob.Kind)
	}
	collision := filepath.Join(s.dir, "scratch", second.ID)
	if err := os.Mkdir(collision, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareScratch(second.ID); err == nil {
		t.Fatal("adopted unowned scratch")
	}
	wait := *waitJob
	if err := s.complete(wait, runtimeapi.Result{Text: "Waiting for both results."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var count, owners int
	if err := s.db.QueryRow(`SELECT count(*),count(DISTINCT t.owner_id) FROM po_work_items i JOIN tasks t ON t.id=i.child_task_id WHERE i.parent_task_id=? AND t.status='queued'`, parent).Scan(&count, &owners); err != nil || count != 2 || owners != 2 {
		t.Fatalf("children=%d owners=%d err=%v", count, owners, err)
	}
	var parentStatus string
	if err := s.db.QueryRow("SELECT status FROM tasks WHERE id=?", parent).Scan(&parentStatus); err != nil || parentStatus != "assigned" {
		t.Fatalf("parent %s: %v", parentStatus, err)
	}
	workers := []job{*first, *second}
	if workers[0].Agent == workers[1].Agent || workers[0].Request.Workspace == workers[1].Request.Workspace {
		t.Fatal("workers did not receive distinct owners and workspaces")
	}
	var artID, model string
	if err := s.db.QueryRow("SELECT id,model FROM agents WHERE project_id='alpha' AND name='Character-Art'").Scan(&artID, &model); err != nil || model != s.opts.WorkerModel {
		t.Fatalf("worker model %q: %v", model, err)
	}
	for i, w := range workers {
		if i == 1 {
			called := false
			runner := runnerFuncs{execute: func(_ context.Context, request runtimeapi.Request) (runtimeapi.Result, error) {
				called = true
				if request.Scratch != "" {
					t.Errorf("collision exposed scratch %q", request.Scratch)
				}
				return runtimeapi.Result{Text: "Evidence gathered."}, nil
			}}
			if err := s.runJob(context.Background(), runner, w); err != nil {
				t.Fatal(err)
			}
			if !called {
				var diagnostic string
				_ = s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", w.ID).Scan(&diagnostic)
				t.Fatalf("unowned collision prevented worker dispatch: %s", diagnostic)
			}
			if _, err := os.Stat(collision); err != nil {
				t.Fatalf("collision removed: %v", err)
			}
		} else if err := s.complete(w, runtimeapi.Result{Text: "Evidence gathered."}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		active := map[string]bool{}
		if i == 0 {
			active[workers[1].Agent] = true
		}
		r, err := s.claim(active)
		if err != nil || r == nil || r.Kind != "review" || r.Task != w.Task {
			t.Fatalf("review %+v: %v", r, err)
		}
		if err := s.complete(*r, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha"}, {Type: "report", Project: "alpha", Recipient: root, Body: "Reviewed evidence."}}}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			// An unrelated uncertain worker must not retain this accepted child's scratch.
			if _, err := s.db.Exec("UPDATE jobs SET status='uncertain' WHERE id=?", workers[1].ID); err != nil {
				t.Fatal(err)
			}
			if err := s.cleanupOneScratch(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(scratch); !os.IsNotExist(err) {
				t.Fatalf("accepted scratch still present: %v", err)
			}
			if _, err := os.Stat(retained); err != nil {
				t.Fatalf("scratch cleanup removed external evidence: %v", err)
			}
			if _, err := os.Stat(collision); err != nil {
				t.Fatalf("unowned directory removed: %v", err)
			}
			if _, err := s.db.Exec("UPDATE jobs SET status='submitted' WHERE id=?", workers[1].ID); err != nil {
				t.Fatal(err)
			}
			early, err := s.claim(map[string]bool{workers[1].Agent: true})
			if err != nil || early == nil || early.Kind != "po_followup" || early.Task != parent {
				t.Fatalf("early followup %+v: %v", early, err)
			}
			var first, other int
			if err := s.db.QueryRow(`SELECT count(*), count(CASE WHEN child_task_id<>? THEN 1 END) FROM po_parent_outcome_events WHERE delivered_source_id=?`, w.Task, early.Source).Scan(&first, &other); err != nil || first != 1 || other != 0 {
				t.Fatalf("early outcomes=%d other=%d: %v", first, other, err)
			}
			if err := s.complete(*early, runtimeapi.Result{Text: "Waiting for the other result."}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	var completed int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_work_items i JOIN tasks t ON t.id=i.child_task_id WHERE i.parent_task_id=? AND t.status='completed'`, parent).Scan(&completed); err != nil || completed != 2 {
		t.Fatalf("completed=%d: %v", completed, err)
	}
	var pending int
	if err := s.db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup' AND status='pending'`, parent).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("parent followups=%d: %v", pending, err)
	}
	follow := followupClaim(t, s)
	if follow.Task != parent {
		t.Fatal("followup belongs to another parent")
	}
	var remainingCount, remainingOther int
	if err := s.db.QueryRow(`SELECT count(*), count(CASE WHEN child_task_id<>? THEN 1 END) FROM po_parent_outcome_events WHERE delivered_source_id=?`, workers[1].Task, follow.Source).Scan(&remainingCount, &remainingOther); err != nil || remainingCount != 1 || remainingOther != 0 {
		t.Fatalf("remaining outcomes=%d other=%d: %v", remainingCount, remainingOther, err)
	}
	if err := s.complete(follow, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Title: "art followup", Body: "Check one remaining approved source.", Recipient: "Character-Art"}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	next, err = s.claim(nil)
	if err != nil || next == nil {
		t.Fatalf("follow-on claim %+v: %v", next, err)
	}
	last, err = s.claim(map[string]bool{next.Agent: true})
	if err != nil || last == nil {
		t.Fatalf("follow-on second claim %+v: %v", last, err)
	}
	third, waitJob := next, last
	if next.Kind == "po_followup" {
		third, waitJob = last, next
	}
	if third.Kind != "work" || third.Agent != artID || waitJob.Kind != "po_followup" {
		t.Fatalf("follow-on worker %+v, planning %+v", third, waitJob)
	}
	wait = *waitJob
	if err := s.complete(wait, runtimeapi.Result{Text: "Waiting for the follow-on result."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.complete(*third, runtimeapi.Result{Text: "Follow-on evidence."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	review, err := s.claim(nil)
	if err != nil || review == nil || review.Kind != "review" || review.Task != third.Task {
		t.Fatalf("follow-on review %+v: %v", review, err)
	}
	if err := s.complete(*review, runtimeapi.Result{Text: "Reviewing the evidence."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	childFollow := followupClaim(t, s)
	if childFollow.Task != third.Task {
		t.Fatal("followup belongs to wrong child")
	}
	var assignmentSeen, receiptSeen bool
	for _, m := range childFollow.Request.Context {
		if m.ID == assignment.Source {
			assignmentSeen = true
		}
		if m.ID == review.Source {
			receiptSeen = true
		}
	}
	if !assignmentSeen || !receiptSeen {
		t.Fatalf("followup parent assignment=%v child receipt=%v", assignmentSeen, receiptSeen)
	}
	if err := s.complete(childFollow, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Project: "alpha"}, {Type: "report", Project: "alpha", Recipient: root, Body: "Follow-on reviewed."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	final := followupClaim(t, s)
	if err := s.complete(final, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Project: "alpha", Recipient: root, Body: "All approved work complete."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT status FROM tasks WHERE id=?", parent).Scan(&parentStatus); err != nil || parentStatus != "completed" {
		var diagnostic string
		_ = s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", final.ID).Scan(&diagnostic)
		t.Fatalf("final parent %s: %v; diagnostic=%s", parentStatus, err, diagnostic)
	}
	var reports int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs WHERE task_id=? AND kind='project_report'", parent).Scan(&reports); err != nil || reports != 1 {
		t.Fatalf("root reports=%d: %v", reports, err)
	}
}
