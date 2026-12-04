package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestStalledPlannerCarriesAuthenticatedUnservedHandoffOnce(t *testing.T) {
	f := newStalledBackboneFixture(t)
	var prior rawJob
	if err := f.s.write(func(tx *sql.Tx) error {
		var err error
		prior, err = scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id IN (SELECT job_id FROM backlog_stall_preparation_turns WHERE snapshot_id=?) AND status='pending'`, f.snapshot))
		if err != nil {
			return err
		}
		if err = prior.decodeRequest(); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE jobs SET status='running' WHERE id=?", prior.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	newDirection := func(note string) string {
		t.Helper()
		origin := newID()
		if code := postBacklogIntake(f.s, origin, note); code != http.StatusCreated {
			t.Fatalf("operator ingress returned %d", code)
		}
		handoff, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
		if err != nil || handoff == nil || handoff.Kind != "operator_message" {
			t.Fatalf("want Root operator turn: %v", err)
		}
		completeBacklogStep(t, f.s, *handoff, runtimeapi.Result{Actions: []runtimeapi.Action{{
			Type: "delegate", Project: "alpha", Title: "Prioritize motion behavior", Body: note,
		}}})

		// Model the already-settled clean rehome with no offered work rows. The
		// direct assignment, Root message and authenticated origin come from ingress.
		if err := f.s.write(func(tx *sql.Tx) error {
			var jobID, task, assignment string
			if err := tx.QueryRow(`SELECT j.id,d.task_id,d.assignment_id FROM direct_root_assignments d
			 JOIN jobs j ON j.task_id=d.task_id AND j.source_id=d.assignment_id WHERE d.origin_id=?`, origin).Scan(&jobID, &task, &assignment); err != nil {
				return err
			}
			req, err := json.Marshal(runtimeapi.Request{IsolatedDirectAssignment: true})
			if err != nil {
				return err
			}
			result, err := json.Marshal(runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Project: "alpha", Recipient: root}}})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE jobs SET status='completed',request=?,result=? WHERE id=?`, req, result, jobID); err != nil {
				return err
			}
			_, err = tx.Exec(`INSERT INTO isolated_direct_assignments(job_id,uncertain_job_id,old_workspace_path,project_id,po_id,task_id,source_id) VALUES(?,?,?,'alpha',?,?,?)`,
				jobID, f.fencedWorkerJob, f.fencedWorkspace, f.po, task, assignment)
			if err != nil {
				return err
			}
			return f.s.reconcileProjectWakes(tx, "alpha")
		}); err != nil {
			t.Fatal(err)
		}
		return origin
	}
	older := newDirection("Earlier motion priority.")
	const note = "Prioritize the independently deliverable motion behavior for this project, with fixture evidence."
	origin := newDirection(note)
	assertAmbiguousStalledHandoff(t, f)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_stall_preparation_turns WHERE snapshot_id=? AND state_key LIKE '%:handoff:%'", f.snapshot)
	completeBacklogStep(t, f.s, prior.job, runtimeapi.Result{Text: "No new independently ready work in the previous check."})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_stall_preparation_turns WHERE snapshot_id=? AND state_key LIKE ?", f.snapshot, "%:handoff:"+origin)
	fresh, err := scanJob(f.s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id IN (SELECT job_id FROM backlog_stall_preparation_turns WHERE snapshot_id=? AND state_key LIKE ?)`, f.snapshot, "%:handoff:"+origin))
	if err != nil {
		t.Fatal(err)
	}
	if err = fresh.decodeRequest(); err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE jobs SET status='running' WHERE id=?", fresh.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(fresh.Request.Context, func(m runtimeapi.Message) bool { return m.ID == origin && m.Text == note && m.Role == "operator" }) ||
		len(fresh.Request.BacklogPlan.Issues) != 2 || !slices.ContainsFunc(fresh.Request.BacklogPlan.Issues, func(i runtimeapi.BacklogIssue) bool { return i.ID == stalledFirstIssue && i.Revision == "r1" }) {
		t.Fatalf("expected exact operator direction and bounded issue offer: context=%+v issues=%+v", fresh.Request.Context, fresh.Request.BacklogPlan.Issues)
	}
	const newNote = "Newest independent network priority."
	newer := newDirection(newNote)
	completeBacklogStep(t, f.s, fresh.job, runtimeapi.Result{Text: "Motion needs a missing fixture input."})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''", fresh.ID)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_stall_preparation_turns WHERE snapshot_id=? AND state_key LIKE ?", f.snapshot, "%:handoff:"+newer)
	next, err := scanJob(f.s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id IN (SELECT job_id FROM backlog_stall_preparation_turns WHERE snapshot_id=? AND state_key LIKE ?)`, f.snapshot, "%:handoff:"+newer))
	if err != nil {
		t.Fatal(err)
	}
	if err = next.decodeRequest(); err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE jobs SET status='running' WHERE id=?", next.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	completeBacklogStep(t, f.s, next.job, runtimeapi.Result{Text: "Newest direction assessed."})
	if err = f.s.write(func(tx *sql.Tx) error {
		queued, err := f.s.scheduleStalledBacklogPreparation(tx, f.snapshot, newID(), newNote)
		if queued || !errors.Is(err, errConflict) {
			t.Fatalf("same-state exact repeat queued=%v, error=%v", queued, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		for _, direction := range []string{origin, newer} {
			if _, err := tx.Exec("UPDATE tasks SET status='completed' WHERE id IN (SELECT task_id FROM direct_root_assignments WHERE origin_id=?)", direction); err != nil {
				return err
			}
		}
		return f.s.reconcileProjectWakes(tx, "alpha")
	}); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_stall_preparation_turns WHERE snapshot_id=? AND state_key LIKE ?", f.snapshot, "%:handoff:"+older)
	for range 2 {
		if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
			t.Fatal(err)
		}
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_stall_preparation_turns WHERE snapshot_id=? AND state_key LIKE ?", f.snapshot, "%:handoff:"+origin)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'", f.fencedWorkerJob)
	earlierExplicit := newID()
	if err = f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE backlog_snapshot_issues SET brief=brief||' changed fixture contract' WHERE snapshot_id=? AND issue_id=?", f.snapshot, stalledFirstIssue); err != nil {
			return err
		}
		queued, err := f.s.scheduleStalledBacklogPreparation(tx, f.snapshot, earlierExplicit, newNote)
		if err == nil && !queued {
			t.Fatal("same words on an updated offer should allow explicit direction")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	latest := newDirection(newNote)
	if err = f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE jobs SET status='completed' WHERE source_id=?", earlierExplicit); err != nil {
			return err
		}
		if direction, err := stalledBacklogNextHandoff(tx, f.snapshot); err != nil || direction.ID != latest {
			t.Fatalf("earlier identical note suppressed a new origin: id=%q err=%v", direction.ID, err)
		}
		if _, err := tx.Exec("UPDATE backlog_snapshot_issues SET brief=brief||' another fixture change' WHERE snapshot_id=? AND issue_id=?", f.snapshot, stalledFirstIssue); err != nil {
			return err
		}
		laterExplicit := newID()
		queued, err := f.s.scheduleStalledBacklogPreparation(tx, f.snapshot, laterExplicit, newNote)
		if err != nil || !queued {
			t.Fatalf("updated offer could not receive explicit first direction: queued=%v err=%v", queued, err)
		}
		if _, err := tx.Exec("UPDATE jobs SET status='completed' WHERE source_id=?", laterExplicit); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE backlog_snapshot_issues SET brief=brief||' offer changed again' WHERE snapshot_id=? AND issue_id=?", f.snapshot, stalledSecondIssue); err != nil {
			return err
		}
		if direction, err := stalledBacklogNextHandoff(tx, f.snapshot); err != nil || direction.ID != "" {
			t.Fatalf("explicitly serviced origin resurfaced after offer changed: id=%q err=%v", direction.ID, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func assertAmbiguousStalledHandoff(t *testing.T, f stalledBackboneFixture) {
	t.Helper()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("SAVEPOINT ambiguous_handoff"); err != nil {
			return err
		}
		snapshot, parent := newID(), newID()
		if _, err := tx.Exec("INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES(?,'alpha','Another current saved parent','assigned',?)", parent, f.po); err != nil {
			return err
		}
		if err := addMessage(tx, snapshot, operator, root, "operator", "Another captured planning scope.", "alpha", ""); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO backlog_snapshots(id,project_id,parent_id,po_id,grant_origin,goal_revision,assignment_id,source_project)
		  SELECT ?,project_id,?,po_id,grant_origin,goal_revision,assignment_id,source_project FROM backlog_snapshots WHERE id=?`, snapshot, parent, f.snapshot); err != nil {
			return err
		}
		if valid, err := backlogSnapshotCurrent(tx, snapshot); err != nil || !valid {
			t.Fatalf("other parent is not current: %t %v", valid, err)
		}
		message, err := stalledBacklogNextHandoff(tx, f.snapshot)
		if message.ID != "" || err != nil {
			t.Fatalf("untargeted direction attached despite two current parents: id=%q err=%v", message.ID, err)
		}
		if _, err = tx.Exec("ROLLBACK TO ambiguous_handoff"); err != nil {
			return err
		}
		_, err = tx.Exec("RELEASE ambiguous_handoff")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
