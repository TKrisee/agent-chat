package service

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func postTaskRetirement(s *Service, task, project, job, id, note string, keepFence bool) int {
	body := fmt.Sprintf(`{"id":%q,"project_id":%q,"uncertain_job_id":%q,"keep_uncertain_fence":%t,"note":%q}`, id, project, job, keepFence, note)
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+task+"/retire", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, req)
	return w.Code
}

func TestOperatorTaskRetirementPreservesEvidenceAndWorkspaceFence(t *testing.T) {
	f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
	defer f.s.Close()
	child, report, review := newID(), newID(), newID()
	const attachmentBody = "the accepted intake artifact"
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.parentA); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Accepted underlying work','completed',?)`, child, f.po); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.parentA, child); err != nil {
			return err
		}
		if err := addMessage(tx, report, f.po, root, "po", "Accepted result.", "alpha", child); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
			VALUES(?,?,'alpha',?,?,'review','completed',X'7B7D',0)`, review, f.po, child, report); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO accepted_task_reports VALUES(?,?,?)`, child, report, review); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO attachments VALUES(?,?,'accepted.txt','text/plain',?)`, newID(), report, []byte(attachmentBody))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before, err := f.s.state()
	if err != nil {
		t.Fatal(err)
	}
	var queuedWithFence bool
	if err := f.s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs j
		JOIN persistent_workspace_jobs pending ON pending.job_id=j.id JOIN persistent_workspace_jobs uncertain
		  ON uncertain.project_id=pending.project_id AND uncertain.agent_id=pending.agent_id AND uncertain.path=pending.path
		WHERE j.id=? AND j.status='pending' AND uncertain.job_id=?)`, f.pendingB, f.uncertain).Scan(&queuedWithFence); err != nil || !queuedWithFence {
		t.Fatalf("fixture has no pending same-workspace job: %v %v", queuedWithFence, err)
	}

	id := newID()
	const note = "Close the parent and preserve the workspace fence."
	if code := postTaskRetirement(f.s, f.parentA, "wrong", f.uncertain, id, note, true); code != http.StatusConflict {
		t.Fatalf("wrong project: %d", code)
	}
	if code := postTaskRetirement(f.s, f.parentA, "alpha", f.pendingB, id, note, true); code != http.StatusConflict {
		t.Fatalf("wrong job: %d", code)
	}
	if code := postTaskRetirement(f.s, f.parentA, "alpha", f.uncertain, id, note, false); code != http.StatusBadRequest {
		t.Fatalf("unacknowledged fence: %d", code)
	}
	for i := 0; i < 2; i++ {
		if code := postTaskRetirement(f.s, f.parentA, "alpha", f.uncertain, id, note, true); code != http.StatusOK {
			t.Fatalf("retirement request %d: %d", i, code)
		}
	}
	if code := postTaskRetirement(f.s, f.parentA, "alpha", f.uncertain, newID(), note, true); code != http.StatusConflict {
		t.Fatalf("duplicate task retirement: %d", code)
	}
	if code := postTaskRetirement(f.s, f.parentA, "alpha", f.uncertain, id, note+" Changed.", true); code != http.StatusConflict {
		t.Fatalf("changed replay: %d", code)
	}
	if job, err := f.s.claim(nil); err != nil || job != nil {
		t.Fatalf("retirement allowed a same-workspace job to claim: %+v %v", job, err)
	}
	if err := f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	after, err := f.s.state()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Jobs) != len(before.Jobs) || len(after.Tasks) != len(before.Tasks) || len(after.Agents) != len(before.Agents) {
		t.Fatalf("workflow rows changed after retirement: %+v", after)
	}
	for _, task := range after.Tasks {
		if task.Retired != (task.ID == f.parentA) || (task.ID == f.parentA && task.Status != "blocked") {
			t.Fatalf("unexpected task projection after retirement: %+v", task)
		}
	}
	for _, job := range after.Jobs {
		if job.Retired || (job.ID == f.uncertain && (job.Status != "uncertain" || job.Superseded || job.Diagnostic != independentPreapplyRoleDiagnostic)) ||
			(job.ID == f.pendingB && job.Status != "pending") {
			t.Fatalf("unexpected job projection after retirement: %+v", job)
		}
	}
	var audit, notices int
	if err := f.s.db.QueryRow(`SELECT
	 (SELECT count(*) FROM messages WHERE id=? AND sender='operator' AND recipient='root' AND role='operator' AND task_id=? AND text=?),
	 (SELECT count(*) FROM messages WHERE sender='service' AND recipient='operator' AND role='system' AND task_id=? AND instr(text,?)>0 AND instr(text,'workspace stays fenced')>0 AND instr(text,'distinct continuation is pending')>0 AND room_id='dm:operator:root')`,
		id, f.parentA, note, f.parentA, f.uncertain).Scan(&audit, &notices); err != nil || audit != 1 || notices != 1 {
		t.Fatalf("audit=%d notices=%d err=%v", audit, notices, err)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		snapshot, err := f.s.statusSnapshot(tx)
		if err != nil {
			return err
		}
		if strings.Contains(snapshot, fmt.Sprintf("  task=%q status=", f.parentA)) ||
			strings.Contains(snapshot, "newest_blocked") ||
			!strings.Contains(snapshot, fmt.Sprintf("job=%q task=%q agent=%q kind=\"po_followup\" status=\"uncertain\"", f.uncertain, f.parentA, f.po)) ||
			!strings.Contains(snapshot, "task_retired=true") {
			return fmt.Errorf("snapshot lost retirement or historical uncertainty: %s", snapshot)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var blob []byte
	if err := f.s.db.QueryRow(`SELECT a.content FROM accepted_task_reports r JOIN attachments a ON a.message_id=r.message_id
		WHERE r.task_id=? AND r.message_id=? AND r.job_id=?`, child, report, review).Scan(&blob); err != nil || string(blob) != attachmentBody {
		t.Fatalf("accepted evidence changed: %q, %v", blob, err)
	}
	payload, err := os.ReadFile(filepath.Join(f.workspace, "rejected-plan.json"))
	if err != nil || string(payload) != rejectedRowMarker {
		t.Fatalf("native workspace evidence changed: %q, %v", payload, err)
	}
}

func TestOperatorTaskRetirementKeepsExactUncertainReviewAvailable(t *testing.T) {
	for _, decision := range []string{"release", "deny"} {
		t.Run(decision, func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer f.s.Close()
			if _, err := f.s.db.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.parentA); err != nil {
				t.Fatal(err)
			}
			review := newID()
			if decision == "deny" {
				if code := f.review(t, review); code != http.StatusAccepted {
					t.Fatalf("pre-retirement review: %d", code)
				}
			}
			if code := postTaskRetirement(f.s, f.parentA, "alpha", f.uncertain, newID(), "Retire this task and preserve the fence.", true); code != http.StatusOK {
				t.Fatalf("retirement: %d", code)
			}
			if job, err := f.s.claim(nil); err != nil || job != nil {
				t.Fatalf("retirement unexpectedly released fence: %+v %v", job, err)
			}
			if code := f.review(t, review); code != http.StatusAccepted {
				t.Fatalf("post-retirement review or replay: %d", code)
			}
			if status, _, _, releases := f.state(t); status != "uncertain" || releases != 0 {
				t.Fatalf("review unexpectedly settled uncertain job: %s releases=%d", status, releases)
			}
			id, want := newID(), http.StatusOK
			if decision == "release" {
				want = http.StatusAccepted
			}
			for i := 0; i < 2; i++ {
				if code := f.decide(t, id, review, decision); code != want {
					t.Fatalf("decision %d: %d", i, code)
				}
			}
			var status string
			var newOnRetired, replacements int
			if err := f.s.db.QueryRow(`SELECT (SELECT status FROM jobs WHERE id=?),
			 (SELECT count(*) FROM po_uncertain_job_rebuilt b JOIN jobs j ON j.id=b.job_id WHERE j.task_id=?),
			 (SELECT count(*) FROM po_uncertain_job_rebuilt b JOIN jobs j ON j.id=b.job_id WHERE j.task_id=? AND b.review_source_id=?)`,
				f.uncertain, f.parentA, f.parentB, review).Scan(&status, &newOnRetired, &replacements); err != nil {
				t.Fatal(err)
			}
			if newOnRetired != 0 || (decision == "deny" && (status != "uncertain" || replacements != 0)) ||
				(decision == "release" && (status != "completed" || replacements != 1)) {
				t.Fatalf("status=%s retired replacements=%d independent replacements=%d", status, newOnRetired, replacements)
			}
		})
	}
}

func TestOperatorTaskRetirementSettlesPendingInformationalReview(t *testing.T) {
	f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
	defer f.s.Close()
	review, source, progress := newID(), newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.parentA); err != nil {
			return err
		}
		var formerHold string
		if err := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND kind='assignment'`, f.parentA).Scan(&formerHold); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status)
		 SELECT id,task_id,project_id,agent_id,'assigned',source_id,source_id,'resolved' FROM jobs WHERE id=?`, formerHold); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_local_holds VALUES(?)`, formerHold); err != nil {
			return err
		}
		if err := addMessage(tx, progress, f.po, root, "po", "Earlier progress on the former hold.", "alpha", f.parentA); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO po_progress_notes VALUES(?); INSERT INTO po_explicit_progress VALUES(?)`, progress, progress); err != nil {
			return err
		}
		if err := addMessage(tx, source, "service", root, "system", "Informational review of the former hold.", "alpha", f.parentA); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
		 VALUES(?,'root','alpha',?,?,'root_hold_decision_review','pending',X'7B7D',0)`, review, f.parentA, source); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO local_hold_decision_reviews VALUES(?,?,?,?,?)`, newID(), formerHold, formerHold, progress, review)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code := postTaskRetirement(f.s, f.parentA, "alpha", f.uncertain, newID(), "Retire while preserving the substantive fence.", true); code != http.StatusOK {
		t.Fatalf("obsolete informational job prevented retirement: %d", code)
	}
	var infoStatus, fenceStatus string
	if err := f.s.db.QueryRow(`SELECT (SELECT status FROM jobs WHERE id=?),(SELECT status FROM jobs WHERE id=?)`,
		review, f.uncertain).Scan(&infoStatus, &fenceStatus); err != nil || infoStatus != "completed" || fenceStatus != "uncertain" {
		t.Fatalf("informational job=%s fence=%s err=%v", infoStatus, fenceStatus, err)
	}
}

func TestOperatorTaskRetirementRejectsOutOfScopeTasks(t *testing.T) {
	for _, scenario := range []string{"not blocked", "unclassified diagnostic", "approval", "hold", "open child", "child task", "prerequisite"} {
		t.Run(scenario, func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer f.s.Close()
			err := f.s.write(func(tx *sql.Tx) error {
				if _, err := tx.Exec(`UPDATE tasks SET status='blocked' WHERE id=?`, f.parentA); err != nil {
					return err
				}
				var err error
				switch scenario {
				case "not blocked":
					_, err = tx.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, f.parentA)
				case "unclassified diagnostic":
					_, err = tx.Exec(`UPDATE jobs SET diagnostic='unknown native effects' WHERE id=?`, f.uncertain)
				case "approval":
					_, err = tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Pending','Pending','pending')`, newID(), f.parentA, f.po)
				case "hold":
					_, err = tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status)
					 SELECT j.id,j.task_id,j.project_id,j.agent_id,'assigned',f.assignment_id,j.source_id,'active'
					 FROM jobs j JOIN po_followups f ON f.source_id=j.source_id WHERE j.id=?`, f.uncertain)
				case "open child":
					_, err = tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.parentA, f.parentB)
				case "child task", "prerequisite":
					_, err = tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.parentB, f.parentA)
					if err == nil && scenario == "prerequisite" {
						child := newID()
						if _, err = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Dependent','queued',?)`, child, f.po); err == nil {
							if _, err = tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.parentB, child); err == nil {
								_, err = tx.Exec(`INSERT INTO po_work_dependencies VALUES(?,?)`, child, f.parentA)
							}
						}
					}
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if code := postTaskRetirement(f.s, f.parentA, "alpha", f.uncertain, newID(), "Attempt retirement.", true); code != http.StatusConflict {
				t.Fatalf("out-of-scope retirement: %d", code)
			}
		})
	}
}

func TestOperatorTaskRetirementMigratesTeamResetMarker(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	dir := s.dir
	reset := newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DROP TABLE project_team_retired;
			CREATE TABLE project_team_retired (
			 kind TEXT NOT NULL CHECK(kind IN ('agent','task','job','approval')),
			 id TEXT NOT NULL, reset_id TEXT NOT NULL REFERENCES project_team_resets(request_id), PRIMARY KEY(kind,id)
			);`); err != nil {
			return err
		}
		if _, err := tx.Exec(stateFeedSchema); err != nil {
			return err
		}
		if err := addMessage(tx, reset, operator, root, "operator", "Existing team reset.", "", ""); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO project_team_resets SELECT ?,'alpha',?,?,seq FROM messages WHERE id=?`, reset, po, po, reset); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO project_team_retired VALUES('task',?,?)`, task, reset)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, dir)
	defer s.Close()
	var id string
	if err := s.db.QueryRow(`SELECT reset_id FROM project_team_retired WHERE kind='task' AND id=?`, task).Scan(&id); err != nil || id != reset {
		t.Fatalf("team reset marker changed: %q %v", id, err)
	}
	if status := postContinuation(s, task, "Attempt a follow-up."); status != http.StatusConflict {
		t.Fatalf("legacy team retirement guard: %d", status)
	}
	view, err := s.state()
	if err != nil || len(view.Tasks) != 1 || !view.Tasks[0].Retired {
		t.Fatalf("legacy task projection: %+v %v", view.Tasks, err)
	}
	if _, err := s.db.Exec(`INSERT INTO project_team_retired(kind,id,reset_id) VALUES('agent',?,?)`, po, reset); err != nil {
		t.Fatal(err)
	}
	var stateFeedRows int
	if err := s.db.QueryRow(`SELECT count(*) FROM state_feed WHERE kind='agent' AND entity=?`, po).Scan(&stateFeedRows); err != nil || stateFeedRows != 1 {
		t.Fatalf("team reset change did not reach state feed: %d %v", stateFeedRows, err)
	}
}
