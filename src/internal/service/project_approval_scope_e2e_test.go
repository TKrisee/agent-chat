package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestProjectApprovalScopesExactQueuedWork(t *testing.T) {
	for _, mode := range []string{"typed", "legacy-exception", "typed-denied", "qualified-revision", "qualified-revise-within-grant", "qualified-retain", "unqualified-approved", "child-gate-before-start", "earlier-child-local-gate"} {
		t.Run(mode, func(t *testing.T) { testProjectApprovalScopesExactQueuedWork(t, mode) })
	}
}

func testProjectApprovalScopesExactQueuedWork(t *testing.T, mode string) {
	t.Helper()
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if got := postBacklogIntake(f.s, newID(), "Continue the project with two separately authorized bounded work items."); got != http.StatusCreated {
		t.Fatalf("ingress %d", got)
	}
	rootJob := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "delegate", Project: "alpha", Title: "Project product decision", Body: "Do the agreed independent work and seek permission where needed."},
	}})
	owner := claimBacklogStep(t, f.s, "assignment")
	originalBrief := "Apply the proposed product change only after approval."
	if mode == "qualified-retain" {
		originalBrief = "Apply only option B for the verified case after approval."
	}
	completeBacklogStep(t, f.s, owner, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Affected work", Body: originalBrief},
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent work", Body: "Check an unrelated input."},
	}})
	var affected, independent string
	for _, v := range []struct {
		title string
		id    *string
	}{{"Affected work", &affected}, {"Independent work", &independent}} {
		if err := f.s.db.QueryRow("SELECT id FROM tasks WHERE project_id='alpha' AND title=?", v.title).Scan(v.id); err != nil {
			var diagnostic string
			_ = f.s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", owner.ID).Scan(&diagnostic)
			t.Fatalf("read exact %s child: %v (%s)", v.title, err, diagnostic)
		}
	}
	if mode == "earlier-child-local-gate" {
		if err := f.s.write(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status)
			 VALUES(?,'alpha',?,?,'Child approval','Wait before starting only the affected child.','pending')`, newID(), affected, f.po)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		work, err := f.s.claim(map[string]bool{f.po: true})
		if err != nil || work == nil || work.Task != independent {
			t.Fatalf("an earlier child-local gate blocked independent work for the same worker: %+v, %v", work, err)
		}
		return
	}
	if mode == "legacy-exception" {
		// Model an already committed historical tracker binding before the card.
		if err := f.s.write(func(tx *sql.Tx) error {
			if _, err := tx.Exec("INSERT INTO project_tracked_issues VALUES('alpha','linear','FIX-112')"); err != nil {
				return err
			}
			_, err := tx.Exec("INSERT INTO project_tracked_issue_work VALUES('alpha','linear','FIX-112','review',?)", independent)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	decision, err := f.s.claim(map[string]bool{f.worker: true})
	if err != nil || decision == nil || decision.Task != owner.Task || decision.Kind != "po_followup" {
		t.Fatalf("claim PO follow-up: %v, %#v", err, decision)
	}

	if !slices.Contains(decision.Request.ProjectApprovalSubjects, affected) || !slices.Contains(decision.Request.ProjectApprovalSubjects, independent) {
		t.Fatalf("PO did not receive offered exact children: %v", decision.Request.ProjectApprovalSubjects)
	}
	action := runtimeapi.Action{Type: "request_approval", Project: "alpha", Title: "Decide product change", Body: "Approve the proposed change on the affected work only."}
	if mode != "legacy-exception" {
		action.DependsOn = []string{affected}
	}
	completeBacklogStep(t, f.s, *decision, runtimeapi.Result{Actions: []runtimeapi.Action{action}})
	var card, independentJob, independentSource string
	if err := f.s.db.QueryRow("SELECT id FROM approvals WHERE task_id=? AND status='pending'", owner.Task).Scan(&card); err != nil {
		t.Fatal(err)
	}
	if err := f.s.db.QueryRow("SELECT id,source_id FROM jobs WHERE task_id=?", independent).Scan(&independentJob, &independentSource); err != nil {
		t.Fatal(err)
	}
	if mode == "legacy-exception" {
		if pending, err := f.s.claim(nil); err != nil || pending != nil {
			t.Fatalf("broad card leaked queued work: %v", err)
		}
		route := "/api/approvals/" + card + "/allow-existing-work"
		post := func(source, issue string) int {
			req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(fmt.Sprintf(`{"job_id":%q,"child_id":%q,"worker_id":%q,"source_id":%q,"issue_source":"linear","issue_id":%q,"issue_role":"review","note":"Independent read-only input check."}`, independentJob, independent, f.worker, source, issue)))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			f.s.Handler(nil).ServeHTTP(w, req)
			return w.Code
		}
		if got := post(newID(), "FIX-112"); got != http.StatusConflict {
			t.Fatalf("foreign source status %d", got)
		}
		if got := post(independentSource, "FIX-113"); got != http.StatusConflict {
			t.Fatalf("mismatched tracked issue status %d", got)
		}
		for range 2 {
			if got := post(independentSource, "FIX-112"); got != http.StatusAccepted {
				t.Fatalf("permit status %d", got)
			}
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM project_approval_work_permissions WHERE approval_id=? AND origin='operator_exception'", card)
	}
	if strings.HasPrefix(mode, "qualified-") || mode == "unqualified-approved" {
		note := ""
		if mode != "unqualified-approved" {
			note = "Choose option B for the verified case only."
		}
		req := httptest.NewRequest(http.MethodPost, "/api/approvals/"+card, strings.NewReader(fmt.Sprintf(`{"decision":"approved","note":%q}`, note)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("approval HTTP %d: %s", w.Code, w.Body.String())
		}
		if note != "" {
			decision := claimBacklogStepWithBusyWorker(t, f, affected)
			if !decision.Request.ProjectApprovalAnswer || !strings.Contains(decision.Request.Instructions, affected) ||
				!slices.ContainsFunc(decision.Request.Context, func(m runtimeapi.Message) bool { return m.Sender == operator && strings.Contains(m.Text, note) }) {
				t.Fatal("exact authenticated answer and affected work did not reach the original PO")
			}
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM project_approval_answers a JOIN approval_deliveries d ON d.approval_id=a.approval_id
				JOIN message_replies q ON q.message_id=a.source_id AND q.parent_id=d.message_id WHERE a.approval_id=?`, card)
			status, err := f.s.state()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(status.Tasks, func(task Task) bool { return task.ID == affected && task.WaitingOnApproval }) {
				t.Fatal("qualified answer automatically opened the affected worker")
			}
			disposition := "needs_revision"
			switch mode {
			case "qualified-retain":
				disposition = "retain_original"
			case "qualified-revise-within-grant":
				disposition = "revise_within_grant"
			}
			completeBacklogStep(t, f.s, *decision, runtimeapi.Result{Text: "Scoped note assessed.", Actions: []runtimeapi.Action{
				{Type: runtimeapi.ProjectApprovalAssessmentAction, Project: "alpha", Task: affected, Body: disposition},
			}})
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM project_approval_assessments WHERE approval_id=? AND child_id=? AND decision=?", card, affected, disposition)
		}
		if mode != "qualified-revision" {
			resumed, err := f.s.claim(map[string]bool{f.po: true})
			if err != nil || resumed == nil || resumed.Task != affected || resumed.Kind != "work" {
				t.Fatalf("exact original dispatch did not resume: %v", err)
			}
			if mode == "qualified-revise-within-grant" {
				if !strings.Contains(resumed.Request.Instructions, note) || !strings.Contains(resumed.Request.Instructions, originalBrief) ||
					!strings.Contains(resumed.Request.Instructions, card) || resumed.Agent != f.worker {
					t.Fatal("approved in-grant revision lost exact note, original scope, card or existing worker")
				}
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM project_approval_assessments WHERE child_id=? AND original_request IS NOT NULL", affected)
				executed := false
				r := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
					if err := runtimeapi.StartThroughGate(ctx, func() error { executed = true; return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					return runtimeapi.Result{Text: "Completed revised fixture within original scope."}, nil
				})
				if err = f.s.runJob(context.Background(), r, *resumed); err != nil || !executed {
					t.Fatalf("revision worker did not run: %v", err)
				}
				accept := func(child string) {
					t.Helper()
					review, err := f.s.claim(map[string]bool{f.worker: true})
					if err != nil || review == nil || review.Task != child || review.Kind != "review" {
						t.Fatalf("revised project child %s has no exact PO review: %v", child, err)
					}
					completeBacklogStep(t, f.s, *review, runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted scoped completion."},
					}})
				}
				accept(affected)
				other, err := f.s.claim(map[string]bool{f.po: true})
				if err != nil || other == nil || other.Task != independent || strings.Contains(other.Request.Instructions, note) ||
					slices.ContainsFunc(other.Request.Context, func(m runtimeapi.Message) bool { return strings.Contains(m.Text, note) }) {
					t.Fatalf("unrelated worker failed claim or received scoped note: %v", err)
				}
				if err = f.s.runJob(context.Background(), r, *other); err != nil {
					t.Fatal(err)
				}
				accept(independent)
				follow := claimBacklogStep(t, f.s, "po_followup")
				if follow.Task != owner.Task {
					t.Fatal("completion moved to a new parent")
				}
				completeBacklogStep(t, f.s, follow, runtimeapi.Result{Actions: []runtimeapi.Action{
					{Type: "report", Recipient: root, Body: "Both authorized fixture results are complete."},
				}})
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='completed'", owner.Task)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE task_id=? AND kind='work'", affected)
			}
			return
		}
	}
	if mode == "typed-denied" {
		req := httptest.NewRequest(http.MethodPost, "/api/approvals/"+card, strings.NewReader(`{"decision":"denied","note":"Do not change the affected product behavior."}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("denial HTTP %d: %s", w.Code, w.Body.String())
		}
	}
	state, err := f.s.state()
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range state.Tasks {
		if task.ID == affected && !task.WaitingOnApproval || task.ID == independent && task.WaitingOnApproval {
			t.Fatalf("inconsistent decision readiness for %s", task.Title)
		}
	}
	work, err := f.s.claim(map[string]bool{f.po: true})
	if err != nil || work == nil || work.ID != independentJob || work.Task != independent {
		t.Fatalf("expected exact independent worker claim: %v", err)
	}
	if mode == "child-gate-before-start" {
		if err := f.s.write(func(tx *sql.Tx) error {
			_, e := tx.Exec(`INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status)
			 VALUES(?,'alpha',?,?,'Child approval','Unrelated child authority gate.','pending')`, newID(), independent, f.po)
			return e
		}); err != nil {
			t.Fatal(err)
		}
	}
	started := false
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		return runtimeapi.Result{Text: "Completed independent input check."}, nil
	})
	if err = f.s.runJob(context.Background(), runner, *work); err != nil || started == (mode == "child-gate-before-start") {
		t.Fatalf("independent launch: started=%v err=%v", started, err)
	}
	if started && (mode == "typed" || mode == "legacy-exception") {
		review, err := f.s.claim(map[string]bool{f.worker: true})
		if err != nil || review == nil || review.Kind != "review" || review.Task != independent {
			t.Fatalf("independent result did not reach its own PO review: %v", err)
		}
		completeBacklogStep(t, f.s, *review, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Independent input check accepted."},
		}})
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_task_reports WHERE task_id=?", independent)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j WHERE j.task_id=? AND j.kind='work' AND j.status='pending'
		AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id)`, affected)
	if mode != "typed-denied" && mode != "qualified-revision" {
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM approvals WHERE id=? AND status='pending'", card)
	}
}

func claimBacklogStepWithBusyWorker(t *testing.T, f fastHandoffE2E, affected string) *job {
	t.Helper()
	decision, err := f.s.claim(map[string]bool{f.worker: true})
	if err != nil || decision == nil || decision.Agent != f.po || decision.Kind != "approval_approved" {
		t.Fatalf("qualified decision did not reach the PO for child %s: %v", affected, err)
	}
	return decision
}
