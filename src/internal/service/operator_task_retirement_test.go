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
