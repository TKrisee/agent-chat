//go:build darwin || linux

package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func retainedCheckoutApprovalFixture(t *testing.T) (*Service, string, runtimeapi.RetainedCheckoutScope, string) {
	t.Helper()
	s, parent, child, worker := parentReportFixture(t)
	t.Cleanup(func() { s.Close() })
	project := "alpha"
	var po, work, workSource, review, workerReceipt, rootJob, assignment string
	for _, q := range []struct {
		sql     string
		args    []any
		targets []any
	}{
		{`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='work'`, []any{child}, []any{&work, &workSource}},
		{`SELECT id,source_id,agent_id FROM jobs WHERE task_id=? AND kind='review'`, []any{child}, []any{&review, &workerReceipt, &po}},
		{`SELECT id,source_id FROM jobs WHERE task_id=? AND kind='assignment'`, []any{parent}, []any{&rootJob, &assignment}},
	} {
		if err := s.db.QueryRow(q.sql, q.args...).Scan(q.targets...); err != nil {
			t.Fatal(err)
		}
	}
	base, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	rootPath := filepath.Join(base, project)
	clean := filepath.Join(rootPath, "clean", work)
	checkout := filepath.Join(clean, "project")
	if err = os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte("original checkout\n")
	if err = os.WriteFile(filepath.Join(checkout, "example.txt"), data, 0600); err != nil {
		t.Fatal(err)
	}
	rootIdentity, err := workspaceIdentity(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	cleanIdentity, err := workspaceIdentity(clean)
	if err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(runtimeapi.Request{ID: work, TaskID: child, ProjectID: project, AgentID: worker, Role: "worker", Kind: "work", Workspace: clean})
	if err != nil {
		t.Fatal(err)
	}
	childReport, parentReport, manifest, revision, origin := newID(), newID(), newID(), newID(), newID()
	scope := runtimeapi.RetainedCheckoutScope{Worker: worker, SourceJob: work, AcceptedReport: childReport, RelativePath: "project"}
	manifestBody := []byte(fmt.Sprintf("retained-checkout-v1\ncheckout\t\"project\"\nfile\t\"example.txt\"\t%x\t%d\n", sha256.Sum256(data), len(data)))
	if err = s.write(func(tx *sql.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`UPDATE jobs SET request=?,result='{}' WHERE id=?`, []any{req, work}},
			{`DELETE FROM scope_draft_confirmations WHERE task_id=?`, []any{parent}},
			{`DELETE FROM jobs WHERE task_id=? AND status='uncertain'`, []any{parent}},
			{`UPDATE tasks SET status='completed' WHERE id=?`, []any{parent}},
			{`INSERT INTO persistent_project_workspaces(project_id,path,identity) VALUES(?,?,?)`, []any{project, rootPath, rootIdentity}},
			{`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`, []any{work, project, worker, clean, cleanIdentity}},
			{`INSERT INTO project_goals VALUES(?,'Approved test goal','active')`, []any{project}},
			{`INSERT INTO project_goal_revisions VALUES(?,?)`, []any{project, revision}},
		} {
			if _, e := tx.Exec(q.sql, q.args...); e != nil {
				return e
			}
		}
		if e := addMessage(tx, origin, operator, root, "operator", "Test goal", "", ""); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO direct_root_assignments VALUES(?,?,?,?,?,?,'active',?)`, parent, project, po, rootJob, origin, assignment, revision); e != nil {
			return e
		}
		if e := addMessage(tx, childReport, po, po, "po", "Accepted checkout", project, child); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO accepted_task_reports VALUES(?,?,?)`, child, childReport, review); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO attachments VALUES(?,?,'retained-checkout.tsv','text/tab-separated-values',?)`, manifest, workerReceipt, manifestBody); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO attachment_shares VALUES(?,?)`, childReport, manifest); e != nil {
			return e
		}
		if e := addMessage(tx, parentReport, po, root, "po", "Checkout preparation completed.", project, parent); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO accepted_task_reports VALUES(?,?,?)`, parent, parentReport, rootJob); e != nil {
			return e
		}
		return s.createPOReportDecision(tx, job{Task: parent, Project: project, Agent: po}, parentReport, runtimeapi.Action{
			Type: "request_approval", Title: "Run an offline local check", Body: "Run one local check of the reviewed checkout.", RetainedCheckout: &scope,
		})
	}); err != nil {
		t.Fatal(err)
	}
	var approval string
	if err = s.db.QueryRow(`SELECT approval_id FROM retained_checkout_intents WHERE source_job_id=?`, work).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	return s, approval, scope, checkout
}

func postRetainedCheckoutApproval(s *Service, id, decision string) int {
	r := httptest.NewRequest("POST", "/api/approvals/"+id, strings.NewReader(`{"decision":"`+decision+`","note":"Use existing offline inputs only."}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, r)
	return w.Code
}

func TestRetainedCheckoutApprovalQueuesOneFreshExactWorker(t *testing.T) {
	for _, choice := range []string{"approved", "denied"} {
		t.Run(choice, func(t *testing.T) {
			s, approval, scope, checkout := retainedCheckoutApprovalFixture(t)
			var before int
			if err := s.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind='work'`).Scan(&before); err != nil || before != 1 {
				t.Fatalf("before approval count=%d, %v", before, err)
			}
			for range 2 {
				if code := postRetainedCheckoutApproval(s, approval, choice); code != 200 {
					t.Fatalf("approval returned %d", code)
				}
			}
			var work, note string
			if err := s.db.QueryRow(`SELECT COALESCE(i.work_job_id,''),n.note FROM retained_checkout_intents i JOIN approval_decision_notes n ON n.approval_id=i.approval_id WHERE i.approval_id=?`, approval).Scan(&work, &note); err != nil || note != "Use existing offline inputs only." {
				t.Fatalf("decision note=%q, %v", note, err)
			}
			if choice == "denied" {
				if work != "" {
					t.Fatal("denied decision queued work")
				}
				return
			}
			if work == "" || work == scope.SourceJob {
				t.Fatalf("expected a fresh worker job, got %q", work)
			}
			raw, err := scanJob(s.db.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", work))
			if err != nil {
				t.Fatal(err)
			}
			if err = raw.decodeRequest(); err != nil {
				t.Fatal(err)
			}
			if raw.Agent != scope.Worker || raw.Request.Workspace != checkout || !raw.Request.RetainedCheckoutWork || raw.Request.Scratch != "" ||
				len(raw.Request.Context) != 1 || !strings.Contains(raw.Request.Context[0].Text, note) {
				t.Fatalf("incorrect lease request: %+v", raw.Request)
			}
			if err = s.write(func(tx *sql.Tx) error { return s.verifyRetainedCheckout(tx, raw.job, true) }); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(checkout, "example.txt"), []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
			if err = s.write(func(tx *sql.Tx) error { return s.verifyRetainedCheckout(tx, raw.job, true) }); err == nil {
				t.Fatal("changed checkout passed launch proof")
			}
			if err = s.write(func(tx *sql.Tx) error { return s.verifyRetainedCheckout(tx, raw.job, false) }); err != nil {
				t.Fatalf("result identity check inspected legitimate new contents: %v", err)
			}
		})
	}
}

func TestRetainedCheckoutWorkerStartsThroughNormalQueueAndReports(t *testing.T) {
	s, approval, scope, checkout := retainedCheckoutApprovalFixture(t)
	if code := postRetainedCheckoutApproval(s, approval, "approved"); code != 200 {
		t.Fatalf("approval returned %d", code)
	}
	j, err := s.claim(map[string]bool{})
	if err != nil || j == nil || j.Agent != scope.Worker || j.Kind != "work" || !j.Request.RetainedCheckoutWork {
		t.Fatalf("worker claim=%+v, %v", j, err)
	}
	started := 0
	ctx := context.Background()
	run := runnerFuncs{
		recover: func(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
			return runtimeapi.Result{}, runtimeapi.NotStarted, nil
		},
		execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if req.Workspace != checkout || req.Scratch != "" {
				t.Fatalf("unexpected worker access: %q, scratch %q", req.Workspace, req.Scratch)
			}
			if e := runtimeapi.StartThroughGate(ctx, func() error { started++; return nil }); e != nil {
				return runtimeapi.Result{}, e
			}
			runtimeapi.NotifyStart(ctx)
			return runtimeapi.Result{Text: "Checked local output and left it in the checkout."}, nil
		},
	}
	if err = s.runJob(ctx, run, *j); err != nil {
		t.Fatal(err)
	}
	if started != 1 {
		t.Fatalf("worker start count=%d", started)
	}
	next, err := s.claim(map[string]bool{})
	if err != nil || next == nil || next.Kind != "review" || next.Task != j.Task {
		t.Fatalf("exact PO review claim=%+v, %v", next, err)
	}
	run.execute = func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if e := runtimeapi.StartThroughGate(ctx, func() error { return nil }); e != nil {
			return runtimeapi.Result{}, e
		}
		runtimeapi.NotifyStart(ctx)
		return runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "accept_result", Project: "alpha"},
			{Type: "report", Project: "alpha", Body: "Verified the local output stayed in the checkout."},
		}}, nil
	}
	if err = s.runJob(ctx, run, *next); err != nil {
		t.Fatal(err)
	}
	var status string
	if err = s.db.QueryRow(`SELECT t.status FROM tasks t JOIN po_work_items i ON i.parent_task_id=t.id WHERE i.child_task_id=?`, j.Task).Scan(&status); err != nil || status != "completed" {
		var diagnostic string
		_ = s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", next.ID).Scan(&diagnostic)
		t.Fatalf("parent status=%q, %v; review diagnostic %s", status, err, diagnostic)
	}
	var receipts int
	if err = s.db.QueryRow("SELECT count(*) FROM messages WHERE room_id='dm:operator:root' AND text='Verified the local output stayed in the checkout.'").Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("visible receipts=%d, %v", receipts, err)
	}
}

func TestLegacyRetainedCheckoutBindsExistingExactDecisionOnlyOnce(t *testing.T) {
	s, approval, scope, _ := retainedCheckoutApprovalFixture(t)
	vote, origin, delivery, relay := newID(), newID(), newID(), newID()
	var body string
	if err := s.write(func(tx *sql.Tx) error {
		var report, task, title string
		if e := tx.QueryRow(`SELECT d.report_message_id,a.task_id,a.title,a.body FROM approvals a JOIN project_report_decisions d ON d.approval_id=a.id WHERE a.id=?`, approval).Scan(&report, &task, &title, &body); e != nil {
			return e
		}
		if _, e := tx.Exec("DELETE FROM retained_checkout_intents WHERE approval_id=?", approval); e != nil {
			return e
		}
		// The legacy association origin and the actual vote are distinct messages.
		if e := addMessage(tx, origin, operator, root, "operator", "Recorded source of existing report association", "", ""); e != nil {
			return e
		}
		if e := addMessage(tx, vote, operator, root, "operator", rootApprovalAnswerText("approved", title, body, "Existing note."), "", ""); e != nil {
			return e
		}
		if e := addMessage(tx, delivery, root, operator, "root", "Accepted checkout delivery", "alpha", task); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
   VALUES(?,'root','alpha',?,?,'project_report','completed','{}',0)`, relay, task, report); e != nil {
			return e
		}
		if _, e := tx.Exec("INSERT INTO project_report_deliveries VALUES(?,?)", relay, delivery); e != nil {
			return e
		}
		if _, e := tx.Exec("UPDATE approvals SET project_id=NULL,task_id=NULL WHERE id=?", approval); e != nil {
			return e
		}
		if e := persistApprovalDecision(tx, approval, "approved", "Existing note."); e != nil {
			return e
		}
		if _, e := tx.Exec("INSERT INTO detached_root_decision_receipts VALUES(?,?)", approval, vote); e != nil {
			return e
		}
		if _, e := tx.Exec("INSERT INTO legacy_report_decision_links VALUES(?,?,?,?)", approval, relay, origin, delivery); e != nil {
			return e
		}
		_, e := tx.Exec("UPDATE project_report_decisions SET decision_message_id=? WHERE approval_id=?", vote, approval)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	post := func(digest string) int {
		payload := fmt.Sprintf(`{"decision_message_id":%q,"report_delivery_id":%q,"approval_body_sha256":%q,"retained_checkout":{"worker":%q,"source_job":%q,"accepted_report":%q,"relative_path":%q}}`,
			vote, delivery, digest, scope.Worker, scope.SourceJob, scope.AcceptedReport, scope.RelativePath)
		r := httptest.NewRequest("POST", "/api/approvals/"+approval+"/associate-retained-checkout", strings.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, r)
		if w.Code == 500 {
			t.Log(w.Body.String())
		}
		return w.Code
	}
	if code := post("bad"); code != 409 {
		t.Fatalf("mismatched approval body=%d", code)
	}
	checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	for range 2 {
		if code := post(checksum); code != 202 {
			t.Fatalf("exact legacy checkout association=%d", code)
		}
	}
	var work, note, decision string
	if err := s.db.QueryRow(`SELECT i.work_job_id,n.note,d.decision_message_id FROM retained_checkout_intents i
 JOIN approval_decision_notes n ON n.approval_id=i.approval_id JOIN project_report_decisions d ON d.approval_id=i.approval_id WHERE i.approval_id=?`, approval).
		Scan(&work, &note, &decision); err != nil || work == "" || note != "Existing note." || decision != vote {
		t.Fatalf("changed prior decision or failed to launch: %q, %q, %q, %v", work, note, decision, err)
	}
	var workers int
	if err := s.db.QueryRow("SELECT count(*) FROM jobs WHERE kind='work'").Scan(&workers); err != nil || workers != 2 {
		t.Fatalf("duplicate dispatch, work count=%d, %v", workers, err)
	}
}

func TestRetainedCheckoutApprovalPreservesCompetingWriter(t *testing.T) {
	s, approval, scope, _ := retainedCheckoutApprovalFixture(t)
	conflict := newID()
	if _, err := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
 SELECT ?,agent_id,project_id,task_id,(SELECT min(id) FROM messages WHERE sender='root'),'work','uncertain','{}',0 FROM jobs WHERE id=?`, conflict, scope.SourceJob); err != nil {
		t.Fatal(err)
	}
	if code := postRetainedCheckoutApproval(s, approval, "approved"); code != 200 {
		t.Fatalf("approval returned %d", code)
	}
	var decision, status, work, failure string
	if err := s.db.QueryRow(`SELECT a.status,old.status,COALESCE(i.work_job_id,''),i.failure FROM retained_checkout_intents i
 JOIN approvals a ON a.id=i.approval_id JOIN jobs old ON old.id=? WHERE i.approval_id=?`, conflict, approval).
		Scan(&decision, &status, &work, &failure); err != nil {
		t.Fatal(err)
	}
	if decision != "approved" || status != "uncertain" || work != "" || failure == "" {
		t.Fatalf("approval=%q writer=%q new work=%q failure=%q", decision, status, work, failure)
	}
}

func TestRetainedCheckoutStaleProofWithholdsActualLaunch(t *testing.T) {
	s, approval, _, checkout := retainedCheckoutApprovalFixture(t)
	if code := postRetainedCheckoutApproval(s, approval, "approved"); code != 200 {
		t.Fatalf("approval returned %d", code)
	}
	j, err := s.claim(map[string]bool{})
	if err != nil || j == nil {
		t.Fatalf("claim=%+v, %v", j, err)
	}
	if err = os.WriteFile(filepath.Join(checkout, "example.txt"), []byte("late change"), 0600); err != nil {
		t.Fatal(err)
	}
	started := false
	run := runnerFuncs{
		recover: func(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
			return runtimeapi.Result{}, runtimeapi.NotStarted, nil
		},
		execute: func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
			return runtimeapi.Result{}, runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil })
		},
	}
	if err = s.runJob(context.Background(), run, *j); err != nil {
		t.Fatal(err)
	}
	var status, diagnostic string
	if err = s.db.QueryRow("SELECT status,diagnostic FROM jobs WHERE id=?", j.ID).Scan(&status, &diagnostic); err != nil {
		t.Fatal(err)
	}
	if started || status != "completed" || !strings.Contains(diagnostic, "Retained checkout did not start") {
		t.Fatalf("started=%t status=%q diagnostic=%q", started, status, diagnostic)
	}
}
