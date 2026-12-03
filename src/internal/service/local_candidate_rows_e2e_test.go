package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestSupplementalCandidateDispatchesDistinctRowsAndPreservesConflict(t *testing.T) {
	for _, scenario := range []string{"parallel workers", "same worker before review", "held sibling", "Root defers", "one report without files"} {
		t.Run(scenario, func(t *testing.T) { exerciseSupplementalCandidates(t, scenario) })
	}
}

func exerciseSupplementalCandidates(t *testing.T, scenario string) {
	t.Helper()
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	grant := newID()
	if got := postBacklogIntake(f.s, grant, "/backlog alpha --snapshot\nThe appointed project owner may queue independent tracked work."); got != http.StatusCreated {
		t.Fatalf("ordinary backlog grant HTTP %d", got)
	}
	var old string
	second := newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if err := tx.QueryRow("SELECT id FROM jobs WHERE task_id=? AND kind='assignment'", f.task).Scan(&old); err != nil {
			return err
		}
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		if _, _, err = f.s.bindPersistentWorkspace(tx, po, "alpha", old); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE jobs SET status='uncertain',diagnostic='prior effects unknown' WHERE id=?", old); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE tasks SET status='blocked' WHERE id=?", f.task); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO agents SELECT ?,'Other worker','worker',project_id,model,effort FROM agents WHERE id=?", second, f.worker); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO project_tracked_issues VALUES('alpha','fixture','SAFE-OLD')"); err != nil {
			return err
		}
		snapshot := newID()
		if err := addMessage(tx, snapshot, operator, f.po, "operator", "Existing pinned snapshot.", "alpha", ""); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO backlog_snapshots(id,project_id,parent_id,po_id,grant_origin,goal_revision,assignment_id,source_project)
		  SELECT ?,'alpha',j.task_id,j.agent_id,grant.origin_id,grant.goal_revision,j.source_id,'fixture-project'
		  FROM jobs j CROSS JOIN root_backlog_grants grant WHERE j.id=? AND grant.origin_id=?`, snapshot, old, grant); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO backlog_snapshot_issues(snapshot_id,issue_id,revision,title,source_status,state_type,description,ordinal,disposition)
		  VALUES(?,'SAFE-1','v0','Old no-action row','Backlog','backlog','Prior no-action note',0,'no_action')`, snapshot); err != nil {
			return err
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// An existing tracked row already has a distinct role. It still owns the
	// whole issue for this conservative supplemental execution intake.
	if _, err := f.s.db.Exec("INSERT INTO project_tracked_issue_work VALUES('alpha','fixture','SAFE-OLD','historical',?)", f.task); err != nil {
		t.Fatal(err)
	}

	id := newID()
	const brief = "Prepare distinct locally scoped evidence for the three exact issues. Shared scope: do not launch the Editor."
	request := fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q,"local_candidate":{"project_id":"alpha","issue_rows":[
  {"tracker_source":"fixture","issue_id":"SAFE-1","issue_revision":"v1","title":"First local fixture","brief":"Return the first independent local file."},
  {"tracker_source":"fixture","issue_id":"SAFE-OLD","issue_revision":"v2","title":"Conflicting fixture","brief":"This exact scope is already reserved."},
  {"tracker_source":"fixture","issue_id":"SAFE-B","issue_revision":"v1","title":"Second local fixture","brief":"Return a different independent local file."},
  {"tracker_source":"fixture","issue_id":"SAFE-LATE","issue_revision":"v1","title":"Late conflict fixture","brief":"Do not launch if this row acquires a reservation."}]}}`, id, brief)
	if got := choiceRequest(f.s, http.MethodPost, "/api/messages", request); got.Code != http.StatusCreated {
		t.Fatalf("supplemental ingress %d: %s", got.Code, got.Body)
	}
	if got := choiceRequest(f.s, http.MethodPost, "/api/messages", request); got.Code != http.StatusOK {
		t.Fatalf("same intake retry %d", got.Code)
	}
	if got := choiceRequest(f.s, http.MethodPost, "/api/messages", strings.Replace(request, "Second local fixture", "Changed scope", 1)); got.Code != http.StatusConflict {
		t.Fatalf("modified intake retry %d", got.Code)
	}
	rootTurn := claimBacklogStep(t, f.s, "operator_message")
	if scenario == "Root defers" {
		completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Text: "Wait for the required input before assigning this work."})
		waitProjectPlanCount(t, f.s, 3, "SELECT count(*) FROM local_candidate_issue_rows WHERE origin_id=? AND disposition='deferred'", id)
		if err := f.s.write(func(tx *sql.Tx) error {
			return guardSupplementalCandidateReservation(tx, job{ID: newID(), Project: "alpha"}, "SAFE-1")
		}); err != nil {
			t.Fatalf("completed deferral left an ordinary issue fenced: %v", err)
		}
		return
	}

	completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Supplemental exact work"}}})
	po := claimBacklogStep(t, f.s, "assignment")
	keys := po.Request.LocalCandidateIssueKeys
	if len(keys) != 4 || !strings.Contains(po.Request.Instructions, "status=conflict") {
		t.Fatalf("bad scoped offer: %v", keys)
	}
	// The production queue must refuse another plan trying to take a live offer.
	if err := f.s.write(func(tx *sql.Tx) error {
		return guardSupplementalCandidateReservation(tx, job{ID: newID(), Project: "alpha"}, "safe-1")
	}); err == nil {
		t.Fatal("ordinary planning could steal the pending supplemental reservation")
	}
	// Supply late persisted evidence as a fixture for an overlapping authority
	// change between claim and apply. It must not drop either independent row.
	if err := f.s.write(func(tx *sql.Tx) error {
		child := newID()
		if _, err := tx.Exec("INSERT INTO tasks VALUES(?,'alpha','Later current work','assigned',?)", child, f.worker); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO project_tracked_issues VALUES('alpha','fixture','SAFE-LATE')"); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO project_tracked_issue_work VALUES('alpha','fixture','SAFE-LATE','later',?)", child)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sameWorker := scenario == "same worker before review"
	heldSibling := scenario == "held sibling"
	otherOwner := second
	if sameWorker {
		otherOwner = f.worker
	}
	completeBacklogStep(t, f.s, po, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Project: "alpha", PlanKey: keys[0], Recipient: f.worker},
		{Type: "queue_work_item", Project: "alpha", PlanKey: keys[1], Recipient: second},
		{Type: "queue_work_item", Project: "alpha", PlanKey: keys[2], Recipient: otherOwner},
		{Type: "queue_work_item", Project: "alpha", PlanKey: keys[3], Recipient: second},
	}})
	waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM local_candidate_issue_rows WHERE origin_id=? AND disposition='assigned'", id)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM local_candidate_issue_rows WHERE origin_id=? AND disposition='conflict' AND worker_job_id IS NULL", id)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM local_candidate_issue_rows WHERE origin_id=? AND disposition='deferred' AND issue_id='SAFE-LATE' AND worker_job_id IS NULL", id)
	if heldSibling {
		if _, err := f.s.db.Exec(`UPDATE tasks SET status='blocked' WHERE id=(SELECT j.task_id FROM jobs j
		 JOIN local_candidate_issue_rows row ON row.worker_job_id=j.id
		 WHERE row.origin_id=? AND row.issue_id='SAFE-B')`, id); err != nil {
			t.Fatal(err)
		}
	}

	first := claimBacklogStep(t, f.s, "work")
	started := make(chan string, 2)
	release := make(chan struct{})
	run := func(turn job, parallel bool) error {
		runner := fastHandoffTestRunner(func(ctx context.Context, r runtimeapi.Request) (runtimeapi.Result, error) {
			if !strings.Contains(r.Instructions, brief) || strings.Contains(r.Instructions, "This exact scope is already reserved.") {
				return runtimeapi.Result{}, fmt.Errorf("worker did not inherit exact shared constraints or received another issue's scope")
			}

			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			if parallel {
				started <- r.AgentID
				<-release
			}
			if scenario == "one report without files" && r.AgentID == second {
				return runtimeapi.Result{Text: "The required local compiler was unavailable."}, nil
			}

			file := filepath.Join(r.Workspace, "fixture.txt")
			if err := os.WriteFile(file, []byte(r.TaskID), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			return runtimeapi.Result{Text: "Actual local fixture output.", Attachments: []runtimeapi.Attachment{{Path: file, Name: "fixture.txt", MediaType: "text/plain"}}}, nil
		})
		return f.s.runJob(context.Background(), runner, turn)
	}
	finished := 2
	if heldSibling {
		finished = 1
		if err := run(first, false); err != nil {
			t.Fatal(err)
		}
	} else if sameWorker {
		if err := run(first, false); err != nil {
			t.Fatal(err)
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE task_id=? AND kind='review' AND status='pending'", first.Task)
		other, err := f.s.claim(map[string]bool{f.po: true})
		if err != nil || other == nil || other.Kind != "work" || other.Agent != first.Agent || other.Request.Workspace == first.Request.Workspace {
			t.Fatalf("same worker could not start the separate item before older review: %v", err)
		}
		if err = run(*other, false); err != nil {
			t.Fatal(err)
		}
	} else {
		other := claimBacklogStep(t, f.s, "work")
		if first.Agent == other.Agent || first.Request.Workspace == other.Request.Workspace || !first.Request.LocalCandidateWork || !other.Request.LocalCandidateWork {
			t.Fatal("independent owners were not admitted to separate isolated workspaces")
		}
		done := make(chan error, 2)
		go func() { done <- run(first, true) }()
		go func() { done <- run(other, true) }()
		for range 2 {
			select {
			case <-started:
			case err := <-done:
				close(release)
				t.Fatalf("worker stopped before overlapping native start: %v", err)
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("both independent workers did not overlap at native start")
			}
		}
		close(release)
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
	}

	for range finished {
		pending, err := f.s.claim(map[string]bool{root: true, f.worker: true, second: true})
		if err != nil || pending == nil || pending.Kind != "review" {
			t.Fatalf("independent review did not start alongside sibling: %v", err)
		}
		review := *pending
		var owner string
		if err := f.s.db.QueryRow("SELECT sender FROM messages WHERE id=?", review.Source).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		reviewText := "Verified the actual local output."
		if scenario == "one report without files" && owner == second {
			reviewText = "The required local compiler was unavailable."
		}

		completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "accept_result", Recipient: owner}, {Type: "report", Body: reviewText},
		}})
		relay, err := f.s.claim(map[string]bool{f.po: true, f.worker: true, second: true})
		if err != nil || relay == nil || relay.Kind != "project_report" {
			t.Fatalf("accepted row did not produce its exact Root relay: %v", err)
		}
		completeBacklogStep(t, f.s, *relay, runtimeapi.Result{Text: "The local fixture is attached."})
	}
	expectedFiles := finished
	if scenario == "one report without files" {
		expectedFiles = 1
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM local_candidate_issue_rows row JOIN jobs r ON r.source_id=row.published_id
		 JOIN project_report_deliveries d ON d.relay_job_id=r.id JOIN messages m ON m.id=d.message_id
		 WHERE row.origin_id=? AND row.issue_id='SAFE-B' AND instr(m.text,'SAFE-B local result. No candidate files were delivered.')=1
		  AND instr(m.text,'local compiler was unavailable')>0 AND NOT EXISTS(SELECT 1 FROM message_attachments a WHERE a.message_id=m.id)`, id)
	}
	waitProjectPlanCount(t, f.s, expectedFiles, `SELECT count(*) FROM local_candidate_issue_rows row JOIN jobs r ON r.source_id=row.published_id
  JOIN project_report_deliveries d ON d.relay_job_id=r.id JOIN message_attachments a ON a.message_id=d.message_id
  WHERE row.origin_id=?`, id)
	if heldSibling {
		waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM job_attempt_timing a JOIN local_candidate_issue_rows row ON row.worker_job_id=a.job_id
		 WHERE row.origin_id=? AND row.issue_id='SAFE-B' AND a.invoked_at IS NOT NULL`, id)
	}

	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup'", po.Task)

	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'", old)
}
