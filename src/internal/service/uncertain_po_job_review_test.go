package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"agentchat/src/internal/codexruntime"
	"agentchat/src/internal/runtimeapi"
)

const rejectedRowMarker = "REJECTED-PLAN-ROW-7f3c"

type rejectionRunner struct {
	runnerFuncs
	reason string
}

func (r rejectionRunner) Diagnostic(runtimeapi.Request) (string, error) { return r.reason, nil }

type uncertainPOFixture struct {
	s                               *Service
	po, parentA, parentB, uncertain string
	evidence, workspace, pendingB   string
}

// newUncertainPOFixture runs one persistent PO follow-up whose native output
// the decoder rejects, then queues an unrelated follow-up for the same PO.
func newUncertainPOFixture(t *testing.T, reason string) uncertainPOFixture {
	t.Helper()
	s, parentA, po, _ := continuationFixture(t)
	f := uncertainPOFixture{s: s, po: po, parentA: parentA, parentB: newID()}
	sourceA := newID()
	if err := s.write(func(tx *sql.Tx) error {
		a, err := getAgent(tx, po)
		if err != nil {
			return err
		}
		if err = addMessage(tx, sourceA, "service", po, "system", "Plan the parent follow-up.", "alpha", parentA); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) SELECT ?,id,1,'assigned',source_id FROM jobs WHERE task_id=? AND kind='assignment'`, sourceA, parentA); err != nil {
			return err
		}
		return s.enqueue(tx, a, "alpha", parentA, sourceA, "po_followup", "Plan the parent.")
	}); err != nil {
		t.Fatalf("fixture step 0: %v", err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil || j.Kind != "po_followup" || j.Task != parentA {
		t.Fatalf("claim A: %+v %v", j, err)
	}
	f.uncertain, f.workspace = j.ID, j.Request.Workspace
	runner := rejectionRunner{reason: reason, runnerFuncs: runnerFuncs{
		execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			if err := os.WriteFile(filepath.Join(req.Workspace, "rejected-plan.json"), []byte(rejectedRowMarker), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			return runtimeapi.Result{}, errors.New("native output rejected")
		},
		recover: func(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
			return runtimeapi.Result{}, runtimeapi.Unknown, nil
		},
	}}
	if err = s.runJob(context.Background(), runner, *j); err != nil {
		t.Fatalf("fixture step 1: %v", err)
	}
	if _, err = s.db.Exec(`UPDATE jobs SET next_at=0 WHERE id=?`, j.ID); err != nil {
		t.Fatalf("fixture step 2: %v", err)
	}
	j, err = s.claim(nil)
	if err != nil || j == nil || j.ID != f.uncertain {
		t.Fatalf("recover A: %+v %v", j, err)
	}
	if err = s.runJob(context.Background(), runner, *j); err != nil {
		t.Fatalf("fixture step 3: %v", err)
	}
	s.diagnosticReader = runner
	var status, diagnostic string
	var result []byte
	if err = s.db.QueryRow(`SELECT status,COALESCE(diagnostic,''),result FROM jobs WHERE id=?`, f.uncertain).Scan(&status, &diagnostic, &result); err != nil || status != "uncertain" || diagnostic != reason || result != nil {
		t.Fatalf("uncertain A: %s %q %v", status, diagnostic, err)
	}
	sourceB, origin := newID(), newID()
	f.evidence = newID()
	if err = s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','other parent','assigned',?)`, f.parentB, po); err != nil {
			return err
		}
		if err := addMessage(tx, sourceB, "service", po, "system", "Continue the other parent.", "alpha", f.parentB); err != nil {
			return err
		}
		assignmentB, assignmentJobB := newID(), newID()
		if err := addMessage(tx, assignmentB, root, po, "root", "other assignment", "alpha", f.parentB); err != nil {
			return err
		}
		assignmentRequest, err := json.Marshal(runtimeapi.Request{ID: assignmentJobB, AgentID: po, Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: f.parentB})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'assignment','completed',?,0)`, assignmentJobB, po, f.parentB, assignmentB, assignmentRequest); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, sourceB, assignmentJobB, assignmentB); err != nil {
			return err
		}
		a, err := getAgent(tx, po)
		if err != nil {
			return err
		}
		if err = s.enqueue(tx, a, "alpha", f.parentB, sourceB, "po_followup", "Continue the other parent."); err != nil {
			return err
		}
		if err = addMessage(tx, origin, operator, root, "operator", "For job "+f.uncertain+" I inspected the PO workspace; external effects remain unknown.", "", ""); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, f.parentB, origin); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision) VALUES(?,'alpha',?,?,?,?, '', '')`, f.parentB, po, assignmentJobB, origin, assignmentB); err != nil {
			return err
		}
		if err = addMessage(tx, f.evidence, root, po, "root", "Operator observation for "+f.uncertain+": external effects remain unknown.", "alpha", ""); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE messages SET at=(SELECT returned_at+1 FROM job_attempt_timing WHERE job_id=? ORDER BY ordinal DESC LIMIT 1) WHERE id=?`, f.uncertain, origin); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO root_evidence_handoffs(message_id,source_id,project_id) VALUES(?,?,'alpha')`, f.evidence, origin)
		return err
	}); err != nil {
		t.Fatalf("fixture step 4: %v", err)
	}
	if err = s.db.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='po_followup'`, sourceB).Scan(&f.pendingB); err != nil {
		t.Fatalf("fixture step 5: %v", err)
	}
	return f
}

func (f uncertainPOFixture) review(t *testing.T, id string) int {
	t.Helper()
	form := url.Values{"id": {id}, "job": {f.uncertain}, "audit": {"I inspected the situation; external effects remain unknown."}}
	r := httptest.NewRequest("POST", "/api/tasks/"+f.parentA+"/review-uncertain-evidence", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", f.parentA)
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	return w.Code
}

func (f uncertainPOFixture) decide(t *testing.T, id, review, decision string) int {
	t.Helper()
	form := url.Values{"id": {id}, "review": {review}, "decision": {decision}, "acknowledge": {uncertainPOReleaseAck}}
	r := httptest.NewRequest("POST", "/api/tasks/"+f.parentA+"/decide-uncertain-po-job", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", f.parentA)
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	return w.Code
}

func (f uncertainPOFixture) state(t *testing.T) (status, diagnostic string, notices, releases int) {
	t.Helper()
	if err := f.s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?`, f.uncertain).Scan(&status, &diagnostic); err != nil {
		t.Fatal(err)
	}
	_ = f.s.db.QueryRow(`SELECT count(*) FROM workflow_notices WHERE event_key=?`, "po-uncertain-release:"+f.uncertain).Scan(&notices)
	_ = f.s.db.QueryRow(`SELECT count(*) FROM po_uncertain_job_releases WHERE uncertain_job_id=?`, f.uncertain).Scan(&releases)
	return
}

func TestUncertainPOJobRequiresExactNativeJournal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("synthetic POSIX CLI")
	}
	f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
	defer f.s.Close()
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "fake-codex")
	const body = "#!/bin/sh\nwhile [ $# -gt 0 ]; do if [ \"$1\" = --output-last-message ]; then shift; out=$1; fi; shift; done\nprintf '%s' '{\"text\":\"\",\"actions\":[{\"type\":\"arbitrary\",\"project\":\"alpha\",\"title\":\"\",\"body\":\"\",\"recipient\":\"\"}],\"attachments\":[]}' > \"$out\"\n"
	if err = os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	runner, err := codexruntime.New(codexruntime.Config{StateDir: filepath.Join(f.s.dir, "codex"), CodexPath: script, JQPath: jq})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := scanJob(f.s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, f.uncertain))
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.decodeRequest(); err != nil {
		t.Fatal(err)
	}
	f.s.diagnosticReader = runner
	if got := f.review(t, newID()); got != 409 {
		t.Fatalf("missing journal review=%d", got)
	}
	if _, err = runner.Execute(context.Background(), raw.Request); !errors.Is(err, codexruntime.ErrUnknown) {
		t.Fatalf("expected native rejection: %v", err)
	}
	changed := raw.Request
	changed.Instructions += " different"
	if reason, err := runner.Diagnostic(changed); err == nil || reason != "" {
		t.Fatalf("changed request accepted: %q %v", reason, err)
	}
	if got := f.review(t, newID()); got != 202 {
		t.Fatalf("exact native journal review=%d", got)
	}
}

func TestUncertainPOJobDeterministicDisposition(t *testing.T) {
	for _, deny := range []bool{false, true} {
		t.Run(strconv.FormatBool(deny), func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer func() { _ = f.s.Close() }()
			var originalSource string
			if err := f.s.db.QueryRow(`SELECT source_id FROM jobs WHERE id=?`, f.pendingB).Scan(&originalSource); err != nil {
				t.Fatal(err)
			}
			events := []string{newID(), newID()}
			receipts := []string{newID(), newID()}
			reports := []string{newID(), newID()}
			files := []string{newID(), newID()}
			reportFiles := []string{newID(), newID()}
			if err := f.s.write(func(tx *sql.Tx) error {
				var worker string
				if e := tx.QueryRow(`SELECT id FROM agents WHERE project_id='alpha' AND role='worker' LIMIT 1`).Scan(&worker); e != nil {
					return e
				}
				for i, event := range events {
					child, source, work := newID(), newID(), newID()
					if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','outcome','completed',?)`, child, f.po); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.parentB, child); e != nil {
						return e
					}
					if e := addMessage(tx, source, f.po, worker, "po", "Original worker instruction", "alpha", child); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','completed',X'7B7D',0)`, work, worker, child, source); e != nil {
						return e
					}
					if e := addMessage(tx, receipts[i], worker, f.po, "worker", "Exact worker receipt", "alpha", child); e != nil {
						return e
					}
					if e := addMessage(tx, reports[i], f.po, f.po, "po", "Accepted child report", "alpha", child); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO attachments VALUES(?,?,?,'text/plain',?)`, files[i], receipts[i], "proof.txt", []byte("proof")); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO attachments VALUES(?,?,?,'text/plain',?)`, reportFiles[i], reports[i], "accepted.txt", []byte("accepted")); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)`, reports[i], files[i]); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'review','completed',X'7B7D',0)`, event, f.po, child, receipts[i]); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO accepted_task_reports VALUES(?,?,?)`, child, reports[i], event); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id,delivered_source_id) VALUES(?,?,?,?)`, event, f.parentB, child, originalSource); e != nil {
						return e
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			review := newID()
			form := url.Values{"id": {review}, "job": {f.uncertain}, "audit": {"I inspected the situation; external effects remain unknown."}}
			r := httptest.NewRequest("POST", "/api/tasks/"+f.parentA+"/review-uncertain-evidence", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.SetPathValue("id", f.parentA)
			w := httptest.NewRecorder()
			f.s.Handler(nil).ServeHTTP(w, r)
			if w.Code != 202 {
				t.Fatalf("review=%d", w.Code)
			}
			for _, want := range []string{f.uncertain, f.pendingB, f.parentB, originalSource, events[0], events[1], "Operator-submitted audit", "existing work folder", "effects remain unknown"} {
				if !strings.Contains(w.Body.String(), want) {
					t.Fatalf("display missing %q", want)
				}
			}
			var pinned string
			if err := f.s.db.QueryRow(`SELECT pinned FROM po_uncertain_job_reviews WHERE source_id=?`, review).Scan(&pinned); err != nil || !strings.Contains(pinned, f.pendingB) || !strings.Contains(pinned, "effects remain unknown") || !strings.Contains(pinned, events[0]) || !strings.Contains(pinned, events[1]) {
				t.Fatalf("pinned assessment missing: %v", err)
			}
			var assessments int
			_ = f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind='po_uncertain_evidence'`).Scan(&assessments)
			if assessments != 0 {
				t.Fatal("model assessment created")
			}
			dir := f.s.dir
			if err := f.s.Close(); err != nil {
				t.Fatal(err)
			}
			f.s = openTest(t, dir)
			f.s.diagnosticReader = rejectionRunner{reason: independentPreapplyRoleDiagnostic}
			decision := "release"
			want := 202
			if deny {
				decision = "deny"
				want = 200
			}
			id := newID()
			if got := f.decide(t, id, review, decision); got != want {
				t.Fatalf("decision=%d", got)
			}
			if got := f.decide(t, id, review, decision); got != want {
				t.Fatalf("idempotent=%d", got)
			}
			if deny {
				if got := f.decide(t, newID(), review, "release"); got != 409 {
					t.Fatalf("release after denial=%d", got)
				}
				return
			}
			var status, diag string
			if err := f.s.db.QueryRow(`SELECT status,diagnostic FROM jobs WHERE id=?`, f.pendingB).Scan(&status, &diag); err != nil || status != "completed" || !strings.Contains(diag, "before native start") {
				t.Fatalf("old pending=%s %s %v", status, diag, err)
			}
			j, err := f.s.claim(nil)
			if err != nil || j == nil || j.ID == f.pendingB || j.Task != f.parentB {
				t.Fatalf("fresh continuation=%+v %v", j, err)
			}
			if strings.Contains(j.Request.Instructions, rejectedRowMarker) {
				t.Fatal("rejected output reused")
			}
			for _, m := range j.Request.Context {
				if m.ID == f.evidence || strings.Contains(m.Text, "Operator-submitted audit") {
					t.Fatal("unrelated handoff or audit leaked to continuation")
				}
			}
			for i := range receipts {
				var receiptOK, reportOK bool
				counts := map[string]int{}
				for _, m := range j.Request.Context {
					if m.ID == receipts[i] {
						receiptOK = true
					}
					if m.ID == reports[i] {
						reportOK = true
					}
					for _, ref := range m.Attachments {
						counts[ref.ID]++
					}
				}
				if !receiptOK || !reportOK || counts[files[i]] != 1 || counts[reportFiles[i]] != 1 {
					t.Fatalf("pinned evidence %d receipt=%v report=%v shared=%d distinct=%d", i, receiptOK, reportOK, counts[files[i]], counts[reportFiles[i]])
				}
			}
			var moved int
			if err := f.s.db.QueryRow(`SELECT count(*) FROM po_parent_outcome_events WHERE delivered_source_id=? AND job_id IN (?,?)`, j.Source, events[0], events[1]).Scan(&moved); err != nil || moved != 2 {
				t.Fatalf("outcome reservations=%d %v", moved, err)
			}
			state, err := f.s.state()
			if err != nil {
				t.Fatal(err)
			}
			var historical bool
			for _, job := range state.Jobs {
				if job.ID == f.uncertain {
					historical = job.Status == "uncertain" && job.Superseded && strings.Contains(job.Diagnostic, "effects remain unverified")
				}
			}
			if !historical {
				t.Fatal("historical uncertainty not projected")
			}
			if err = f.s.runJob(context.Background(), runnerFuncs{execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				return runtimeapi.Result{Text: "Continued."}, nil
			}}, *j); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUncertainPOJobRejectsChangedSuccessorSet(t *testing.T) {
	f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
	defer f.s.Close()
	review := newID()
	if got := f.review(t, review); got != 202 {
		t.Fatalf("review=%d", got)
	}
	if _, err := f.s.db.Exec(`UPDATE jobs SET request=X'7B7D' WHERE id=?`, f.pendingB); err != nil {
		t.Fatal(err)
	}
	if got := f.decide(t, newID(), review, "release"); got != 409 {
		t.Fatalf("changed successor=%d", got)
	}
	if status, _, _, _ := f.state(t); status != "uncertain" {
		t.Fatalf("old job=%s", status)
	}
}

func TestUncertainPOJobRejectsOutcomeDrift(t *testing.T) {
	f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
	defer f.s.Close()
	review := newID()
	if got := f.review(t, review); got != 202 {
		t.Fatalf("review=%d", got)
	}
	if _, err := f.s.db.Exec(`INSERT INTO po_parent_outcome_events(job_id,parent_task_id,child_task_id,delivered_source_id) SELECT ?,?,?,source_id FROM jobs WHERE id=?`, f.uncertain, f.parentB, f.parentA, f.pendingB); err != nil {
		t.Fatal(err)
	}
	if got := f.decide(t, newID(), review, "release"); got != 409 {
		t.Fatalf("changed outcome=%d", got)
	}
	if status, _, _, _ := f.state(t); status != "uncertain" {
		t.Fatalf("old job=%s", status)
	}
}

func TestUncertainPOJobRejectsChangedOwner(t *testing.T) {
	f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
	defer f.s.Close()
	review := newID()
	if got := f.review(t, review); got != 202 {
		t.Fatalf("review=%d", got)
	}
	other := newID()
	if _, err := f.s.db.Exec(`INSERT INTO agents VALUES(?,'Other','po','alpha','model','medium')`, other); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec(`UPDATE projects SET po_id=? WHERE id='alpha'`, other); err != nil {
		t.Fatal(err)
	}
	if got := f.decide(t, newID(), review, "release"); got != 409 {
		t.Fatalf("changed owner=%d", got)
	}
	if status, _, _, _ := f.state(t); status != "uncertain" {
		t.Fatalf("old job=%s", status)
	}
}

func TestUncertainPOJobFreshContinuationFencesChangedGoal(t *testing.T) {
	for _, when := range []string{"claim", "start", "apply"} {
		t.Run(when, func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer f.s.Close()
			review := newID()
			if got := f.review(t, review); got != 202 {
				t.Fatalf("review=%d", got)
			}
			if got := f.decide(t, newID(), review, "release"); got != 202 {
				t.Fatalf("release=%d", got)
			}
			var j *job
			var err error
			if when != "claim" {
				j, err = f.s.claim(nil)
				if err != nil || j == nil {
					t.Fatalf("claim=%+v %v", j, err)
				}
			}
			if _, err = f.s.db.Exec(`UPDATE direct_root_assignments SET goal_revision='changed' WHERE task_id=?`, f.parentB); err != nil {
				t.Fatal(err)
			}
			if when == "claim" {
				j, err = f.s.claim(nil)
				if err != nil || j != nil {
					t.Fatalf("stale claim=%+v %v", j, err)
				}
			} else if when == "start" {
				started := false
				err = f.s.runJob(context.Background(), runnerFuncs{execute: func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
					return runtimeapi.Result{}, runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil })
				}}, *j)
				if err != nil || started {
					t.Fatalf("stale start=%v %v", started, err)
				}
			} else {
				err = f.s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: "Worker", Title: "Unauthorized", Body: "Do not run."}}}, nil, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			var n int
			if err = f.s.db.QueryRow(`SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, f.parentB).Scan(&n); err != nil || n != 0 {
				t.Fatalf("stale effects=%d %v", n, err)
			}
		})
	}
}

func TestUncertainPOJobRejectsAdditionalPending(t *testing.T) {
	for _, mode := range []string{"additional pending"} {
		t.Run(mode, func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer f.s.Close()
			switch mode {
			case "additional pending":
				id, source := newID(), newID()
				if err := f.s.write(func(tx *sql.Tx) error {
					if e := addMessage(tx, source, "service", f.po, "system", "Other queued job", "alpha", f.parentB); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'po_evidence','pending',X'7B7D',0)`, id, f.po, f.parentB, source); e != nil {
						return e
					}
					_, e := tx.Exec(`INSERT INTO persistent_workspace_jobs(job_id,project_id,agent_id,path) VALUES(?,'alpha',?,?)`, id, f.po, f.workspace)
					return e
				}); err != nil {
					t.Fatal(err)
				}
			}
			if got := f.review(t, newID()); got != 409 {
				t.Fatalf("review=%d", got)
			}
			if status, _, _, _ := f.state(t); status != "uncertain" {
				t.Fatalf("old job=%s", status)
			}
		})
	}
}

func TestUncertainPOJobFinalizedIndependentCustody(t *testing.T) {
	for _, bad := range []bool{false, true} {
		t.Run(strconv.FormatBool(bad), func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer f.s.Close()
			err := f.s.write(func(tx *sql.Tx) error {
				var worker string
				if e := tx.QueryRow(`SELECT id FROM agents WHERE project_id='alpha' AND role='worker' LIMIT 1`).Scan(&worker); e != nil {
					return e
				}
				child, input, receipt, work := newID(), newID(), newID(), newID()
				if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','separate child','completed',?)`, child, f.po); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.parentB, child); e != nil {
					return e
				}
				if e := addMessage(tx, input, f.po, worker, "po", "Authorized instruction", "alpha", child); e != nil {
					return e
				}
				if e := addMessage(tx, receipt, worker, f.po, "worker", "Independent receipt", "alpha", child); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'alpha',?,?,'work','completed',X'7B7D',X'7B7D',0)`, work, worker, child, input); e != nil {
					return e
				}
				for _, mode := range []string{"review", "continuation"} {
					id, source := newID(), receipt
					kind := "review"
					req := runtimeapi.Request{ID: id, AgentID: f.po, Role: "po", ProjectID: "alpha", TaskID: child, Kind: kind, Workspace: filepath.Join(f.s.dir, "clean", id), IndependentReviewIsolation: true}
					if mode == "continuation" {
						source = newID()
						if e := addMessage(tx, source, "service", f.po, "system", "Continue receipt", "alpha", child); e != nil {
							return e
						}
						kind = "po_followup"
						req.Kind = kind
						req.IndependentReviewIsolation = false
						req.IndependentPOContinuationIsolation = true
					}
					payload, e := json.Marshal(req)
					if e != nil {
						return e
					}
					status := "completed"
					if bad && mode == "continuation" {
						status = "uncertain"
					}
					if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'alpha',?,?,?,?,?,X'7B7D',0)`, id, f.po, child, source, kind, status, payload); e != nil {
						return e
					}
					if _, e = tx.Exec(`INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at,invoked_at,returned_at,settled_at,outcome) VALUES(?,1,1,2,3,4,'completed')`, id); e != nil {
						return e
					}
					if _, e = tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,'alpha',?,?,?)`, id, f.po, filepath.Join(f.s.dir, "clean", id), "fixture"); e != nil {
						return e
					}
					if mode == "review" {
						_, e = tx.Exec(`INSERT INTO independent_review_workspaces(job_id,uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,receipt_id,source_id,work_job_id,work_source_id) VALUES(?,?,?,'alpha',?,?,?,?,?,?,?)`, id, f.uncertain, f.workspace, f.po, f.parentB, child, receipt, source, work, input)
					} else {
						_, e = tx.Exec(`INSERT INTO independent_po_continuation_workspaces(job_id,uncertain_job_id,uncertain_workspace_path,project_id,po_id,parent_task_id,child_task_id,source_id,mode,assignment_id,receipt_id,work_job_id,work_source_id) VALUES(?,?,?,'alpha',?,?,?,?,'review',?,?,?,?)`, id, f.uncertain, f.workspace, f.po, f.parentB, child, source, input, receipt, work, input)
					}
					if e != nil {
						return e
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			form := url.Values{"id": {newID()}, "job": {f.uncertain}, "audit": {"I inspected the situation; external effects remain unknown."}}
			req := httptest.NewRequest("POST", "/api/tasks/"+f.parentA+"/review-uncertain-evidence", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			f.s.Handler(nil).ServeHTTP(w, req)
			got := w.Code
			if !bad && got != 202 {
				t.Fatalf("finalized history review=%d", got)
			}
			if bad && got != 409 {
				t.Fatalf("unsettled history review=%d", got)
			}
			if bad && !strings.Contains(w.Body.String(), "Independent custody history is unresolved or inconsistent") {
				t.Fatalf("missing actionable reason: %s", w.Body.String())
			}
		})
	}
}
