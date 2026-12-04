//go:build darwin || linux

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

// approvalStage drives a saved-backlog parent to a decided operator approval
// the way the live parent got there: the planner admits the issue, the child
// is accepted, the outcome follow-up requests the approval and the operator
// decides it with a short note. It returns the claimed decision job.
func approvalStage(t *testing.T, decision string) (stallFixture, job, string) {
	t.Helper()
	f := newStallFixture(t, 0)
	f.work(t, "INL-7001")
	f.accept(t)
	requester := f.claim(t, "po_followup")
	if requester.Task != f.parent {
		t.Fatalf("follow-up for %s, want parent", requester.Task)
	}
	completeBacklogStep(t, f.s, requester, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "request_approval", Project: "alpha", Title: "Decide the victory rule", Body: "Choose option A or B.",
	}}})
	var approval string
	if err := f.s.db.QueryRow(`SELECT id FROM approvals WHERE task_id=? AND requested_by=? AND status='pending'`, f.parent, f.po).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/approvals/"+approval, strings.NewReader(`{"decision":"`+decision+`","note":"B"}`))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("id", approval)
	w := httptest.NewRecorder()
	f.s.decideApproval(w, r)
	if w.Code != 200 {
		t.Fatalf("decision=%d %s", w.Code, w.Body.String())
	}
	decided := f.claim(t, "approval_"+decision)
	if decided.Task != f.parent || decided.Agent != f.po {
		t.Fatalf("decision job for %s/%s, want parent PO", decided.Agent, decided.Task)
	}
	return f, decided, approval
}

// runNative runs a claimed job through the real native runner and decoder.
func runNative(t *testing.T, f stallFixture, j job, result runtimeapi.Result) {
	t.Helper()
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	body = providerFixtureWire(t, j, body)
	dir := t.TempDir()
	output := filepath.Join(dir, "result.json")
	if err = os.WriteFile(output, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err = f.s.runJob(context.Background(), nativeFixtureRunner(t, filepath.Join(dir, "native"), output), j); err != nil {
		t.Fatal(err)
	}
}

func runDecisionAssignmentFixture(t *testing.T, f fastHandoffE2E, j job, result runtimeapi.Result) {
	t.Helper()
	runNative(t, stallFixture{fastHandoffE2E: f}, j, result)
}

// The live defect: the operator approved a saved-backlog parent's decision and
// the PO queued work. The planning follow-up that queueing creates is
// triggered by the approval turn, which the follow-up lookup did not accept,
// so the whole result was rejected and both work items were discarded.
func TestSnapshotApprovalApprovedQueuesWork(t *testing.T) {
	f, decided, _ := approvalStage(t, "approved")
	defer f.s.Close()
	runNative(t, f, decided, runtimeapi.Result{Text: "Queued the approved rule.", Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Recipient: f.worker, Title: "Apply the approved rule", Body: "Implement option B."},
		{Type: "report_progress", Recipient: "root", Body: "The operator chose option B; the rule is queued."},
	}, Attachments: []runtimeapi.Attachment{}})
	if d := jobDiagnostic(t, f, decided.ID); d != "" {
		t.Fatalf("approval turn rejected: %s", d)
	}
	if status := f.parentStatus(t); status != "assigned" {
		t.Fatalf("parent %s, want assigned", status)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM po_work_items i JOIN tasks c ON c.id=i.child_task_id
		WHERE i.parent_task_id=? AND c.title='Apply the approved rule' AND c.status='queued'`, f.parent); n != 1 {
		t.Fatalf("queued approved work items = %d, want 1", n)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM po_followups p JOIN jobs next ON next.source_id=p.source_id
		WHERE p.trigger_id=? AND next.task_id=? AND next.kind='po_followup' AND next.status='pending'`, decided.ID, f.parent); n != 1 {
		t.Fatal("the planning follow-up was not triggered by the approval turn")
	}
	planning := f.claimParent(t)
	if planning.Task != f.parent {
		t.Fatalf("follow-up for %s, want parent", planning.Task)
	}
	completeBacklogStep(t, f.s, planning, runtimeapi.Result{Text: "Waiting for the approved work."})
	if d := jobDiagnostic(t, f, planning.ID); d != "" {
		t.Fatalf("approval-triggered follow-up rejected: %s", d)
	}
	f.reconcileTwiceUnchanged(t)
}

// claimParent claims the parent follow-up with the worker busy, the way the
// scheduler skips an occupied worker.
func (f stallFixture) claimParent(t *testing.T) job {
	t.Helper()
	next, err := f.s.claim(map[string]bool{f.worker: true, f.second: true})
	if err != nil || next == nil || next.Kind != "po_followup" || next.Task != f.parent {
		t.Fatalf("want parent po_followup, got %+v: %v", next, err)
	}
	return *next
}

// A no-action approval turn and a denial acknowledgment wake the PO once on
// the parent through the decision's own follow-up, which then runs cleanly.
func TestSnapshotApprovalDecisionNoActionContinues(t *testing.T) {
	for _, decision := range []string{"approved", "denied"} {
		t.Run(decision, func(t *testing.T) {
			f, decided, _ := approvalStage(t, decision)
			defer f.s.Close()
			runNative(t, f, decided, runtimeapi.Result{Text: "Acknowledged the operator decision.", Actions: []runtimeapi.Action{}, Attachments: []runtimeapi.Attachment{}})
			if d := jobDiagnostic(t, f, decided.ID); d != "" {
				t.Fatalf("decision turn rejected: %s", d)
			}
			if n := stallCount(t, f.s, `SELECT count(*) FROM po_followups p JOIN jobs next ON next.source_id=p.source_id
				WHERE p.trigger_id=? AND p.note_id=? AND next.task_id=? AND next.kind='po_followup' AND next.status='pending'`, decided.ID, decided.Source, f.parent); n != 1 {
				t.Fatalf("decision follow-ups = %d, want 1", n)
			}
			next := f.claimParent(t)
			found := false
			for _, m := range next.Request.Context {
				found = found || m.ID == decided.Source
			}
			if !found {
				t.Fatal("the follow-up does not carry the operator decision")
			}
			completeBacklogStep(t, f.s, next, runtimeapi.Result{Text: "No further action."})
			if d := jobDiagnostic(t, f, next.ID); d != "" {
				t.Fatalf("decision follow-up rejected: %s", d)
			}
			if n := stallCount(t, f.s, `SELECT count(*) FROM messages WHERE sender='service' AND recipient=? AND instr(text,'invalid runtime result')>0`, operator); n != 0 {
				t.Fatal("the operator received a raw diagnostic")
			}
		})
	}
}

// followupLineage evaluates the follow-up lookup for source with its trigger
// replaced by trigger, after mutate, in a transaction that is rolled back.
func followupLineage(t *testing.T, f stallFixture, source, trigger, mutate string) bool {
	t.Helper()
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if mutate != "" {
		if _, err = tx.Exec(mutate); err != nil {
			t.Fatal(err)
		}
	}
	a, err := getAgent(tx, f.po)
	if err != nil {
		t.Fatal(err)
	}
	pf, err := readPOFollowup(tx, source)
	if err != nil {
		t.Fatal(err)
	}
	if trigger != "" {
		pf.trigger = trigger
	}
	ok, err := backlogFollowupAssignmentCurrent(tx, a, "alpha", f.parent, source, "", pf)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// The fallback binds only the approval's recorded lineage: this parent, this
// PO, the recorded clean requesting follow-up of the current snapshot, and the
// recorded decision message. Text is never compared, so a changed decision
// text or note still binds. Each mutation is rolled back.
func TestSnapshotApprovalFollowupLineageIsExact(t *testing.T) {
	f, decided, approval := approvalStage(t, "approved")
	defer f.s.Close()
	runNative(t, f, decided, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Recipient: f.worker, Title: "Apply the approved rule", Body: "Implement option B."},
	}, Attachments: []runtimeapi.Attachment{}})
	var source string
	if err := f.s.db.QueryRow(`SELECT source_id FROM po_followups WHERE trigger_id=?`, decided.ID).Scan(&source); err != nil {
		t.Fatal(err)
	}
	other := newID()
	for name, c := range map[string]struct {
		mutate string
		want   bool
	}{
		"current":               {``, true},
		"decision text changed": {`UPDATE messages SET text='Operator decision recorded elsewhere.' WHERE id='` + decided.Source + `'`, true},
		"note changed":          {`UPDATE approval_decision_notes SET note='A' WHERE approval_id='` + approval + `'`, true},
		"no recorded origin":    {`DELETE FROM approval_origins WHERE approval_id='` + approval + `'`, false},
		"origin is the trigger": {`UPDATE approval_origins SET requester_job_id='` + decided.ID + `' WHERE approval_id='` + approval + `'`, false},
		"other task":            {`UPDATE approvals SET task_id=(SELECT id FROM tasks WHERE id<>'` + f.parent + `' LIMIT 1) WHERE id='` + approval + `'`, false},
		"other PO":              {`UPDATE approvals SET requested_by='root' WHERE id='` + approval + `'`, false},
		"still pending":         {`UPDATE approvals SET status='pending' WHERE id='` + approval + `'`, false},
		"rejected origin":       {`UPDATE jobs SET diagnostic='invalid runtime result: fixture' WHERE kind='po_followup' AND status='completed' AND task_id='` + f.parent + `'`, false},
		"origin elsewhere":      {`UPDATE po_followups SET assignment_id='` + decided.Source + `' WHERE source_id IN (SELECT source_id FROM jobs WHERE kind='po_followup' AND status='completed' AND task_id='` + f.parent + `')`, false},
		"superseded plan":       {`UPDATE project_goal_revisions SET revision='` + other + `' WHERE project_id='alpha'`, false},
		"denied turn":           {`UPDATE jobs SET kind='approval_denied' WHERE id='` + decided.ID + `'`, false},
	} {
		t.Run(name, func(t *testing.T) {
			if ok := followupLineage(t, f, source, "", c.mutate); ok != c.want {
				t.Fatalf("lineage accepted=%v, want %v", ok, c.want)
			}
		})
	}
}

// Two cards on the same parent from the same PO have identical title, body
// and note. Only the card the follow-up requested has a recorded origin. Both
// are approved; only the requested card's decision turn binds the follow-up,
// and the duplicate's decision never does.
func TestSnapshotApprovalIdenticalCardsBindExactly(t *testing.T) {
	f := newStallFixture(t, 0, 1)
	defer f.s.Close()
	f.work(t, "INL-7001")
	fence := f.fence(t, f.second)
	f.accept(t)
	requester := f.claim(t, "po_followup")
	completeBacklogStep(t, f.s, requester, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "request_approval", Project: "alpha", Title: "Decide the victory rule", Body: "Choose option A or B.",
	}}})
	var requested string
	if err := f.s.db.QueryRow(`SELECT id FROM approvals WHERE task_id=? AND status='pending'`, f.parent).Scan(&requested); err != nil {
		t.Fatal(err)
	}
	duplicate := newID()
	if _, err := f.s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decide the victory rule','Choose option A or B.','pending')`, duplicate, f.parent, f.po); err != nil {
		t.Fatal(err)
	}
	decide := func(id string) {
		r := httptest.NewRequest("POST", "/api/approvals/"+id, strings.NewReader(`{"decision":"approved","note":"B"}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		f.s.decideApproval(w, r)
		if w.Code != 200 {
			t.Fatalf("decision=%d %s", w.Code, w.Body.String())
		}
	}
	// The duplicate is decided first so a first-match lookup cannot pass.
	decide(duplicate)
	decide(requested)
	var forged, real string
	if err := f.s.db.QueryRow(`SELECT (SELECT j.id FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.kind='approval_approved' AND j.task_id=? ORDER BY m.seq LIMIT 1),
		(SELECT j.id FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.kind='approval_approved' AND j.task_id=? ORDER BY m.seq DESC LIMIT 1)`, f.parent, f.parent).Scan(&forged, &real); err != nil || forged == real {
		t.Fatalf("decision turns %s %s: %v", forged, real, err)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs j JOIN messages a ON a.id=j.source_id JOIN jobs k ON k.id=? JOIN messages b ON b.id=k.source_id WHERE j.id=? AND a.text=b.text`, real, forged); n != 1 {
		t.Fatal("the two decision messages are not textually identical")
	}
	first := f.claim(t, "approval_approved")
	if first.ID != forged {
		t.Fatalf("claimed %s, want the duplicate's decision first", first.ID)
	}
	runNative(t, f, first, runtimeapi.Result{Text: "Queued the approved rule.", Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Recipient: f.worker, Title: "Apply the duplicate rule", Body: "Implement option B."},
	}, Attachments: []runtimeapi.Attachment{}})
	var diagnostic string
	if err := f.s.db.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?`, forged).Scan(&diagnostic); err != nil {
		t.Fatal(err)
	}
	if diagnostic != "invalid runtime result: follow-up assignment unavailable" {
		t.Fatalf("the duplicate's decision turn bound the follow-up: diagnostic=%q", diagnostic)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM tasks WHERE title='Apply the duplicate rule'`) + stallCount(t, f.s, `SELECT count(*) FROM po_followups WHERE trigger_id=?`, forged); n != 0 {
		t.Fatal("the duplicate's decision queued work or a follow-up")
	}
	// The requested card's turn binds without a manual parent-state repair.
	if status := f.parentStatus(t); status != "assigned" {
		t.Fatalf("a rejected approval callback fenced the saved plan: %s", status)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE id IN (?,?) AND status IN ('pending','uncertain')`, f.childJob(t, "INL-7002"), fence); n != 2 {
		t.Fatal("the rejected callback changed the saved child or its worker fence")
	}
	f.settle(t, fence)
	f.work(t, "INL-7002")
	second := f.claim(t, "approval_approved")
	if second.ID != real {
		t.Fatalf("claimed %s, want the requested card's decision", second.ID)
	}
	runNative(t, f, second, runtimeapi.Result{Text: "Queued the approved rule.", Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Recipient: f.worker, Title: "Apply the approved rule", Body: "Implement option B."},
	}, Attachments: []runtimeapi.Attachment{}})
	if d := jobDiagnostic(t, f, real); d != "" {
		t.Fatalf("the requested card's decision turn was rejected: %s", d)
	}
	var source string
	if err := f.s.db.QueryRow(`SELECT source_id FROM po_followups WHERE trigger_id=?`, real).Scan(&source); err != nil {
		t.Fatal(err)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM approval_origins WHERE approval_id=? AND requester_job_id=? AND decision_id=(SELECT source_id FROM jobs WHERE id=?)`, requested, requester.ID, real); n != 1 {
		t.Fatal("the requested card's origin does not record its requester and decision")
	}
	if !followupLineage(t, f, source, "", "") || followupLineage(t, f, source, forged, `UPDATE jobs SET diagnostic=NULL WHERE id='`+forged+`'`) {
		t.Fatal("lineage did not bind exactly the requested card")
	}
}

func TestRestoreRejectedSavedBacklogApprovalKeepsExistingScope(t *testing.T) {
	f := newStallFixture(t, 0, 1)
	defer f.s.Close()
	f.work(t, "INL-7001")
	fence := f.fence(t, f.second)
	f.accept(t)
	requester := f.claim(t, "po_followup")
	completeBacklogStep(t, f.s, requester, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "request_approval", Project: "alpha", Title: "Decide the objective", Body: "Choose option A or B.",
	}}})
	var approval string
	if err := f.s.db.QueryRow(`SELECT id FROM approvals WHERE task_id=? AND status='pending'`, f.parent).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	// The historical app delivered the card before it tracked approval origins.
	if _, err := f.s.db.Exec(`DELETE FROM approval_origins WHERE approval_id=?`, approval); err != nil {
		t.Fatal(err)
	}
	if response := choiceRequest(f.s, "POST", "/api/approvals/"+approval, `{"decision":"approved","note":"B"}`); response.Code != 200 {
		t.Fatalf("approval: %d %s", response.Code, response.Body.String())
	}
	callback := f.claim(t, "approval_approved")
	runNative(t, f, callback, runtimeapi.Result{Text: "Queued the approved rule.", Attachments: []runtimeapi.Attachment{}, Actions: []runtimeapi.Action{{
		Type: "queue_work_item", Recipient: f.worker, Title: "Apply an unbound decision", Body: "Implement option B.",
	}}})
	if diagnostic := jobDiagnostic(t, f, callback.ID); diagnostic != rejectedBacklogFollowup {
		t.Fatalf("historic rejection was not reproduced: %q", diagnostic)
	}
	// Recreate only the parent state and notice recorded by the old service.
	// The actual callback result, attempt, card and decision stay untouched.
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.parent); err != nil {
			return err
		}
		return workflowNotice(tx, "alpha", "blocked:"+callback.ID, "A task could not continue and needs attention.")
	}); err != nil {
		t.Fatal(err)
	}
	if response := choiceRequest(f.s, "POST", "/api/projects/alpha/stop", ""); response.Code != 200 {
		t.Fatalf("stop: %d %s", response.Code, response.Body.String())
	}
	request, note := newID(), restoreBacklogApprovalPrefix+callback.ID
	if code := postContinuationID(f.s, f.parent, note, request); code != 409 {
		t.Fatalf("restoration under a production stop: %d", code)
	}
	if response := choiceRequest(f.s, "POST", "/api/projects/alpha/resume", ""); response.Code != 200 {
		t.Fatalf("resume: %d %s", response.Code, response.Body.String())
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		snapshot, err := f.s.statusSnapshot(tx)
		if err == nil && !strings.Contains(snapshot, "/continue "+f.parent+" "+note) {
			t.Fatalf("status does not offer exact saved-plan restoration:\n%s", snapshot)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code := postContinuation(f.s, f.parent, restoreBacklogApprovalPrefix+newID()); code != 409 {
		t.Fatalf("wrong callback: %d", code)
	}
	for range 2 {
		form := url.Values{"id": {request}, "note": {note}}
		req := httptest.NewRequest("POST", "/api/tasks/"+f.parent+"/continue-po", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(response, req)
		if response.Code != 202 || response.Header().Get("X-Agent-Chat-Continuation") != "saved-backlog-restored" {
			t.Fatalf("restore: %d %v %s", response.Code, response.Header(), response.Body.String())
		}
	}
	if code := postContinuation(f.s, f.parent, note); code != 409 {
		t.Fatalf("second restoration: %d", code)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM backlog_approval_continuations WHERE failed_job_id=? AND source_id=?`, callback.ID, request); n != 1 {
		t.Fatalf("restoration receipts: %d", n)
	}
	if status, diagnostic := f.parentStatus(t), jobDiagnostic(t, f, callback.ID); status != "assigned" || diagnostic != rejectedBacklogFollowup {
		t.Fatalf("restoration changed the failed outcome: %q %q", status, diagnostic)
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM jobs WHERE (id=? AND status='uncertain') OR (id=? AND status='pending')`, fence, f.childJob(t, "INL-7002")); n != 2 {
		t.Fatal("existing work or its fence changed")
	}
	if n := stallCount(t, f.s, `SELECT count(*) FROM tasks WHERE title='Apply an unbound decision'`); n != 0 {
		t.Fatal("restoration applied the rejected decision")
	}
	f.settle(t, fence)
	f.work(t, "INL-7002")
	f.accept(t)
}
