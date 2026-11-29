package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestRecoverReviewBatchMemberAppliesOnlySavedPair(t *testing.T) {
	s, batch, accepted, ids, result, approval := reviewBatchRecoveryFixture(t)
	if err := s.finish(batch, result); err != nil {
		t.Fatal(err)
	}
	view, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(view.Jobs, func(j Job) bool {
		return j.ID == ids.member && j.Kind == "review" && j.Status == "pending" &&
			j.Diagnostic == "Batched review needs reconciliation; ask Root before retrying."
	}) {
		t.Fatal("fenced member diagnostic was omitted from the operator state")
	}
	var outcomes int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE job_id=?`, ids.member).Scan(&outcomes); err != nil || outcomes != 0 {
		t.Fatalf("the original review reserved its completion event before recovery: %d, %v", outcomes, err)
	}
	recovered := installBatchRecoveryJournal(t, s, batch.ID, result, runtimeapi.Completed)
	postBatchRecovery(t, s, ids, http.StatusConflict, "eligibility changed")
	if _, err := s.db.Exec(`UPDATE approvals SET status='denied' WHERE id=?`, approval); err != nil {
		t.Fatal(err)
	}
	postBatchRecovery(t, s, ids, http.StatusAccepted, "")
	postBatchRecovery(t, s, ids, http.StatusAccepted, "")
	retry := ids
	retry.request = newID()
	postBatchRecovery(t, s, retry, http.StatusConflict, "exact fenced review")
	if *recovered != 2 {
		t.Fatalf("native verification ran %d times, want once per eligible request before and after the gate cleared", *recovered)
	}
	var siblingReports, targetReports, recoveries, memberships int
	if err := s.db.QueryRow(`SELECT
		(SELECT count(*) FROM accepted_task_reports WHERE task_id=?),
		(SELECT count(*) FROM accepted_task_reports WHERE task_id=?),
		(SELECT count(*) FROM po_review_batch_recoveries WHERE request_id=? AND leader_id=? AND member_id=?),
		(SELECT count(*) FROM po_review_batch_members WHERE leader_id=?)`,
		accepted.Task, ids.task, ids.request, ids.leader, ids.member, ids.leader).Scan(&siblingReports, &targetReports, &recoveries, &memberships); err != nil {
		t.Fatal(err)
	}
	if siblingReports != 1 || targetReports != 1 || recoveries != 1 || memberships != 0 {
		t.Fatalf("reports accepted=%d target=%d recoveries=%d memberships=%d", siblingReports, targetReports, recoveries, memberships)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE job_id=? AND child_task_id=?`, ids.member, ids.task).Scan(&outcomes); err != nil || outcomes != 1 {
		t.Fatalf("recovered review completion event: %d, %v", outcomes, err)
	}
	assertBatchMemberPhase(t, s, ids, "completed", "completed")
}

func TestRecoverReviewBatchMemberLeavesUnverifiedMemberFenced(t *testing.T) {
	for _, mode := range []string{"malformed", "foreign", "foreign-task-companion", "foreign-type-companion", "stale-receipt", "stopped", "invalid-recipient", "unknown-leader", "unknown-journal", "different-journal", "late-private-sibling"} {
		t.Run(mode, func(t *testing.T) {
			s, batch, sibling, ids, saved, approval := reviewBatchRecoveryFixture(t)
			if mode == "malformed" {
				saved.Actions = saved.Actions[:len(saved.Actions)-1]
			}
			if mode == "invalid-recipient" {
				saved.Actions[3].Recipient = newID()
			}
			if mode == "foreign-task-companion" {
				saved.Actions = append(saved.Actions, runtimeapi.Action{Type: "report", Task: newID(), Body: "Outside the batch."})
			}
			if mode == "foreign-type-companion" {
				saved.Actions = append(saved.Actions, runtimeapi.Action{Type: "post_group", Task: saved.Actions[0].Task, Body: "Outside the review schema."})
			}
			if mode == "unknown-leader" {
				if err := s.disposition(batch.ID, "uncertain", "unknown batch outcome", 0); err != nil {
					t.Fatal(err)
				}
			} else if err := s.finish(batch, saved); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE approvals SET status='denied' WHERE id=?`, approval); err != nil {
				t.Fatal(err)
			}
			incoming := ids
			journalState := runtimeapi.Completed
			want := "no complete saved receipt-only decision"
			switch mode {
			case "foreign":
				incoming.receipt = newID()
				want = "exact fenced review"
			case "foreign-task-companion", "foreign-type-companion":
				want = "saved batch actions exceed the review scope"
			case "stale-receipt":
				if err := s.write(func(tx *sql.Tx) error {
					return addMessage(tx, newID(), saved.Actions[2].Recipient, batch.Agent, "worker", "New worker evidence", batch.Project, ids.task)
				}); err != nil {
					t.Fatal(err)
				}
				want = "original receipt is no longer current"
			case "unknown-leader":
				want = "no completed journal result"
			case "stopped":
				if _, err := s.db.Exec(`UPDATE projects SET stopped=1 WHERE id=?`, batch.Project); err != nil {
					t.Fatal(err)
				}
				want = "eligibility changed"
			case "invalid-recipient":
				want = "no longer passes current review rules"
			case "late-private-sibling":
				var state string
				var memberships int
				if err := s.db.QueryRow(`SELECT t.status, (SELECT count(*) FROM po_review_batch_members b JOIN jobs j ON j.id=b.member_id WHERE b.leader_id=? AND j.task_id=t.id) FROM tasks t WHERE t.id=?`,
					ids.leader, sibling.Task).Scan(&state, &memberships); err != nil || state != "completed" || memberships != 0 {
					t.Fatalf("expected accepted sibling with its batch membership removed: %s, %d, %v", state, memberships, err)
				}
				if err := s.write(func(tx *sql.Tx) error {
					return addMessage(tx, newID(), operator, batch.Agent, "operator", "Private note on the accepted sibling.", batch.Project, sibling.Task)
				}); err != nil {
					t.Fatal(err)
				}
				want = "protected operator input was found for this batch"
			case "unknown-journal", "different-journal":
				want = "could not be verified"
				if mode == "unknown-journal" {
					journalState = runtimeapi.Unknown
				} else {
					saved.Actions[3].Body = "Different native report."
				}
			}
			installBatchRecoveryJournal(t, s, batch.ID, saved, journalState)
			postBatchRecovery(t, s, incoming, http.StatusConflict, want)
			assertBatchMemberPhase(t, s, ids, "pending", "review")
			var n int
			if err := s.db.QueryRow(`SELECT count(*) FROM po_review_batch_recoveries WHERE member_id=?`, ids.member).Scan(&n); err != nil || n != 0 {
				t.Fatalf("recovery records=%d: %v", n, err)
			}
		})
	}
}

func reviewBatchRecoveryFixture(t *testing.T) (*Service, job, job, reviewBatchRecoveryIDs, runtimeapi.Result, string) {
	t.Helper()
	s, first, parent, worker, other := childReviewFixture(t)
	t.Cleanup(func() { _ = s.Close() })
	secondTask, receipt := newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		owner, err := getAgent(tx, first.Agent)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM jobs WHERE id=?`, first.ID); err != nil {
			return err
		}
		if err := s.enqueue(tx, owner, first.Project, first.Task, first.Source, "review", "Review the first receipt."); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','second','review',?)`, secondTask, first.Agent); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, secondTask); err != nil {
			return err
		}
		if err := addMessage(tx, receipt, other, first.Agent, "worker", "Second receipt.", first.Project, secondTask); err != nil {
			return err
		}
		return s.enqueue(tx, owner, first.Project, secondTask, receipt, "review", "Review the second receipt.")
	}); err != nil {
		t.Fatal(err)
	}
	batch, err := s.claim(nil)
	if err != nil || batch == nil || batch.Kind != "po_review_batch" || len(batch.Request.ReviewBatch) != 2 {
		t.Fatalf("batch=%+v: %v", batch, err)
	}
	ids := reviewBatchRecoveryIDs{request: newID(), leader: batch.ID, task: secondTask, receipt: receipt}
	for _, item := range batch.Request.ReviewBatch {
		if item.TaskID == secondTask {
			ids.member = item.JobID
		}
	}
	if ids.member == "" {
		t.Fatal("batch did not pin the second review")
	}
	approval := newID()
	if _, err := s.db.Exec(`INSERT INTO approvals VALUES(?,?,?,?,'Review gate','Explicit decision needed','pending')`, approval, first.Project, secondTask, first.Agent); err != nil {
		t.Fatal(err)
	}
	result := runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Project: first.Project, Task: first.Task, Recipient: worker},
		{Type: "report", Project: first.Project, Task: first.Task, Body: "First reviewed."},
		{Type: "accept_result", Project: first.Project, Task: secondTask, Recipient: other},
		{Type: "report", Project: first.Project, Task: secondTask, Body: "Second reviewed."},
	}}
	return s, *batch, first, ids, result, approval
}

func installBatchRecoveryJournal(t *testing.T, s *Service, leader string, result runtimeapi.Result, state runtimeapi.State) *int {
	t.Helper()
	recovered := 0
	runner := &setupFixture{state: "ready", runnerFuncs: runnerFuncs{
		execute: func(context.Context, runtimeapi.Request) (runtimeapi.Result, error) {
			t.Fatal("receipt-only recovery tried to execute a native turn")
			return runtimeapi.Result{}, nil
		},
		recover: func(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
			if req.ID != leader || req.Kind != "po_review_batch" {
				t.Fatalf("wrong recovery request: %s %s", req.ID, req.Kind)
			}
			recovered++
			return result, state, nil
		},
	}}
	if err := s.ConfigureRuntime(context.Background(), runner); err != nil {
		t.Fatal(err)
	}
	return &recovered
}

func postBatchRecovery(t *testing.T, s *Service, ids reviewBatchRecoveryIDs, status int, diagnostic string) {
	t.Helper()
	fields := url.Values{"id": {ids.request}, "leader": {ids.leader}, "member": {ids.member}, "receipt": {ids.receipt}}
	req := httptest.NewRequest("POST", "/api/tasks/"+ids.task+"/recover-review-batch-member", strings.NewReader(fields.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, req)
	if w.Code != status || !strings.Contains(w.Body.String(), diagnostic) {
		t.Fatalf("recovery response=%d %s, want %d with %q", w.Code, w.Body, status, diagnostic)
	}
}

func assertBatchMemberPhase(t *testing.T, s *Service, ids reviewBatchRecoveryIDs, jobState, taskState string) {
	t.Helper()
	var actualJob, actualTask string
	err := s.db.QueryRow(`SELECT j.status,t.status FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.id=?`, ids.member).Scan(&actualJob, &actualTask)
	if err != nil || actualJob != jobState || actualTask != taskState {
		t.Fatalf("member job=%s task=%s: %v", actualJob, actualTask, err)
	}
}
