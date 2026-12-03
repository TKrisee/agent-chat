package service

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRootHoldEvidenceRefreshRequiresNewAppEvidence(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	assigned := activeAssignment(t, f.s, f.task, f.po)
	completeBacklogStep(t, f.s, assigned, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "hold_task", Project: "alpha", Recipient: root, Body: "Identify the saved prerequisite before proceeding.",
	}}})
	initial := claimBacklogStep(t, f.s, "task_blocked")
	result := runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "resolve_hold", Project: "alpha", Task: f.task, Body: strings.Repeat("x", 4133),
	}}}
	completeBacklogStep(t, f.s, initial, result)
	first := claimBacklogStep(t, f.s, runtimeapi.LocalHoldAnswerAssessmentKind)
	completeBacklogStep(t, f.s, first, runtimeapi.Result{Text: "No saved backlog evidence is available."})
	post := func(route string, form url.Values) int {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, route, strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		reply := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(reply, request)
		return reply.Code
	}
	refresh := "/api/tasks/" + f.task + "/refresh-root-hold-evidence"
	exact := url.Values{"hold": {assigned.ID}, "review": {initial.ID}}
	if status := post(refresh, exact); status != http.StatusConflict {
		t.Fatalf("unchanged evidence status %d", status)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); err != nil {
			return err
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	if status := post("/api/projects/alpha/backlog-snapshot", url.Values{
		"id": {newID()}, "source_project": {"fixture"}, "pagination_complete": {"true"},
		"issue_id": {"EVIDENCE-1"}, "revision": {"r1"}, "title": {"Audited fixture prerequisite"},
		"status": {"Done"}, "state_type": {"completed"}, "description": {"Independently accepted evidence."},
	}); status != http.StatusAccepted {
		t.Fatalf("snapshot input status %d", status)
	}
	plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "plan_backlog_issue", BacklogIssueID: "EVIDENCE-1", BacklogIssueRevision: "r1",
		BacklogDisposition: "no_action", Body: "Tracker receipt accepted; no separate work is necessary.",
	}}})
	if status := post(refresh, url.Values{"hold": {newID()}, "review": {initial.ID}}); status != http.StatusConflict {
		t.Fatalf("foreign hold status %d", status)
	}
	for i := 0; i < 2; i++ {
		if status := post(refresh, exact); status != http.StatusConflict {
			t.Fatalf("unrelated same-project snapshot was accepted on retry %d: status %d", i, status)
		}
	}

	if err := f.s.write(func(tx *sql.Tx) error {
		actor, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		source := newID()
		if err = addMessage(tx, source, f.po, root, "po", "Review the new evidence within the same hold.", "alpha", f.task); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE task_holds SET root_source_id=? WHERE job_id=? AND status='active'`, source, assigned.ID); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO task_internal_wakes(source_id) VALUES(?)`, source); err != nil {
			return err
		}
		return f.s.enqueue(tx, actor, "alpha", f.task, source, "task_blocked", "Review the same hold under separately available exact scope.")
	}); err != nil {
		t.Fatal(err)
	}
	repeat := claimBacklogStep(t, f.s, "task_blocked")
	completeBacklogStep(t, f.s, repeat, result)
	var terminalNotices int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM messages
		WHERE sender='service' AND recipient='operator' AND task_id=?
		AND room_id=? AND text LIKE 'invalid runtime result: resolve_hold body is 4133 UTF-8 bytes; limit 4096.%no further review was queued.'`,
		f.task, directRoom(operator, root)).Scan(&terminalNotices); err != nil || terminalNotices != 1 {
		t.Fatalf("visible repeated rejection notices %d, %v", terminalNotices, err)
	}
	var total int
	var status string
	if err := f.s.db.QueryRow(`SELECT h.status,(SELECT count(*) FROM root_hold_evidence_assessments r
		WHERE r.hold_job_id=h.job_id) FROM task_holds h WHERE h.job_id=?`, assigned.ID).Scan(&status, &total); err != nil || status != "active" || total != 1 {
		t.Fatalf("hold %s, assessments %d, %v", status, total, err)
	}
}

func TestRootHoldEvidenceRefreshOnExactSavedPlan(t *testing.T) {
	for _, denied := range []bool{false, true} {
		name := "material linked work receipt"
		if denied {
			name = "existing denied card"
		}
		t.Run(name, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			if _, err := f.s.db.Exec("UPDATE tasks SET status='completed' WHERE id=?", f.task); err != nil {
				t.Fatal(err)
			}
			postForm := func(route string, form url.Values) int {
				t.Helper()
				request := httptest.NewRequest(http.MethodPost, route, strings.NewReader(form.Encode()))
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				reply := httptest.NewRecorder()
				f.s.Handler(nil).ServeHTTP(reply, request)
				return reply.Code
			}
			if err := f.s.write(func(tx *sql.Tx) error {
				if _, err := tx.Exec("UPDATE messages SET text=? WHERE id=?", testBacklogIntake, f.priorOrigin); err != nil {
					return err
				}
				return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
			}); err != nil {
				t.Fatal(err)
			}
			snapshot := newID()
			if status := postForm("/api/projects/alpha/backlog-snapshot", url.Values{
				"id": {snapshot}, "source_project": {"fixture"}, "pagination_complete": {"true"},
				"issue_id": {"EXACT-1"}, "revision": {"r1"}, "title": {"Exact saved prerequisite"},
				"status": {"Open"}, "state_type": {"unstarted"}, "description": {"Return independently accepted evidence."},
			}); status != http.StatusAccepted {
				t.Fatalf("snapshot input status %d", status)
			}
			plan := claimBacklogStep(t, f.s, runtimeapi.BacklogPlanKind)
			completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "plan_backlog_issue", BacklogIssueID: "EXACT-1", BacklogIssueRevision: "r1",
				BacklogDisposition: "ready", Recipient: f.worker, Title: "Verify exact evidence", Body: "Return the independent fixture evidence.",
			}}})
			work := claimBacklogStep(t, f.s, "work")
			var parent string
			if err := f.s.db.QueryRow("SELECT parent_id FROM backlog_snapshots WHERE id=?", snapshot).Scan(&parent); err != nil {
				t.Fatal(err)
			}
			// A saved planner itself is taskless. Seed the prior authorized
			// Root assignment on its exact parent before the standard hold action.
			if err := f.s.write(func(tx *sql.Tx) error {
				source := newID()
				if err := addMessage(tx, source, root, f.po, "root", "Review the exact saved plan.", "alpha", parent); err != nil {
					return err
				}
				_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
					VALUES(?,?,'alpha',?,?,'assignment','completed',?,0)`, newID(), f.po, parent, source, []byte("{}"))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			assigned := activeAssignment(t, f.s, parent, f.po)
			completeBacklogStep(t, f.s, assigned, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "hold_task", Project: "alpha", Recipient: root, Body: "Review the pending evidence on this exact saved plan.",
			}}})
			// The independently claimed worker and the project owner occupy
			// their lanes while Root handles this hold. Coarse clocks may give
			// other eligible jobs the same queue timestamp as the Root turn.
			claimRoot := func(kind string) job {
				t.Helper()
				next, err := f.s.claim(map[string]bool{f.worker: true, f.po: true})
				if err != nil || next == nil {
					t.Fatalf("claim %s on the exact Root hold: %v", kind, err)
				}
				if next.Kind != kind || next.Agent != root || next.Task != parent {
					t.Fatalf("want Root %s on %s, got %s on %s", kind, parent, next.Kind, next.Task)
				}
				return *next
			}
			initial := claimRoot("task_blocked")
			completeBacklogStep(t, f.s, initial, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "resolve_hold", Project: "alpha", Task: parent, Body: strings.Repeat("x", 4133),
			}}})
			first := claimRoot(runtimeapi.LocalHoldAnswerAssessmentKind)
			completeBacklogStep(t, f.s, first, runtimeapi.Result{Text: "The linked worker has yet to return evidence."})
			refresh := "/api/tasks/" + parent + "/refresh-root-hold-evidence"
			exact := url.Values{"hold": {assigned.ID}, "review": {initial.ID}}
			if _, err := f.s.db.Exec("UPDATE jobs SET diagnostic='Transient job note' WHERE id=?", work.ID); err != nil {
				t.Fatal(err)
			}
			if status := postForm(refresh, exact); status != http.StatusConflict {
				t.Fatalf("transient diagnostic enabled refresh: %d", status)
			}
			if _, err := f.s.db.Exec("UPDATE jobs SET diagnostic=NULL WHERE id=?", work.ID); err != nil {
				t.Fatal(err)
			}
			completeBacklogStep(t, f.s, work, runtimeapi.Result{Text: "Independent fixture evidence is ready for PO review."})
			review := claimBacklogStep(t, f.s, "review")
			completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "accept_result", Recipient: f.worker,
			}, {Type: "report", Body: "Reviewed the exact evidence and accepted it."}}})
			wantAssessments := 2
			if denied {
				var card string
				if err := f.s.write(func(tx *sql.Tx) error {
					if err := f.s.requestRootHoldApproval(tx, initial, runtimeapi.Action{
						Type: "request_approval", Project: "alpha", Title: "Pre-existing scoped decision",
						Body: "Assess approval for a separate, bounded option.",
					}); err != nil {
						return err
					}
					return tx.QueryRow("SELECT approval_id FROM root_hold_approvals WHERE hold_job_id=?", assigned.ID).Scan(&card)
				}); err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(http.MethodPost, "/api/approvals/"+card, strings.NewReader(`{"decision":"denied"}`))
				request.Header.Set("Content-Type", "application/json")
				reply := httptest.NewRecorder()
				f.s.Handler(nil).ServeHTTP(reply, request)
				if reply.Code != http.StatusOK {
					t.Fatalf("deny existing card %d: %s", reply.Code, reply.Body.String())
				}
				if status := postForm(refresh, exact); status != http.StatusConflict {
					t.Fatalf("denied card bypassed by refresh: %d", status)
				}
				wantAssessments = 1
			} else {
				for i := 0; i < 2; i++ {
					if status := postForm(refresh, exact); status != http.StatusAccepted {
						t.Fatalf("material evidence refresh status on attempt %d: %d", i, status)
					}
				}
				second := claimRoot(runtimeapi.LocalHoldAnswerAssessmentKind)
				if second.ID == first.ID || !strings.Contains(second.Request.Context[0].Text, "status=completed") {
					t.Fatalf("assessment did not receive material linked evidence: %+v", second.Request.Context)
				}
				completeBacklogStep(t, f.s, second, runtimeapi.Result{Text: "The linked worker result was accepted."})
				if status := postForm(refresh, exact); status != http.StatusAccepted {
					t.Fatalf("settled refresh replay status %d", status)
				}
			}
			var status string
			var assessments, decisions int
			if err := f.s.db.QueryRow(`SELECT h.status,
				(SELECT count(*) FROM root_hold_evidence_assessments r WHERE r.hold_job_id=h.job_id),
				(SELECT count(*) FROM root_hold_decisions d WHERE d.hold_job_id=h.job_id)
				FROM task_holds h WHERE h.job_id=?`, assigned.ID).Scan(&status, &assessments, &decisions); err != nil ||
				status != "active" || assessments != wantAssessments || decisions != 0 {
				t.Fatalf("hold=%s assessments=%d decisions=%d err=%v", status, assessments, decisions, err)
			}
		})
	}
}
