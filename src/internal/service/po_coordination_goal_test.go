package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"strings"
	"testing"
)

func TestCoordinationRejectsGoalChangedDuringPOTurn(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if err := f.s.write(func(tx *sql.Tx) error {
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`DELETE FROM jobs WHERE source_id=? AND kind='assignment'`, f.priorAssignment); err != nil {
			return err
		}
		return f.s.enqueue(tx, po, "alpha", f.task, f.priorAssignment, "assignment", "Plan the existing assignment.")
	}); err != nil {
		t.Fatal(err)
	}
	j, err := f.s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim: %v", err)
	}
	if !j.Request.POCoordination {
		t.Fatal("eligible PO request lacks coordination capability")
	}
	if _, err = f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
		t.Fatal(err)
	}
	result := runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent", Body: "Inspect the fixture."},
		{Type: "request_root_decision", Project: "alpha", Recipient: f.worker, Title: "Pinned", Body: "Inspect the approved fixture."},
	}}
	if err = f.s.complete(*j, result, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var status, diagnostic, parent string
	var children, requests int
	if err = f.s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?`, j.ID).Scan(&status, &diagnostic); err != nil {
		t.Fatal(err)
	}
	if err = f.s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, f.task).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if err = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_work_items WHERE parent_task_id=?),(SELECT count(*) FROM po_coordination_requests WHERE source_job_id=?)`, f.task, j.ID).Scan(&children, &requests); err != nil {
		t.Fatal(err)
	}
	if status != "completed" || !strings.Contains(diagnostic, "coordination authority unavailable") || parent != "assigned" || children != 0 || requests != 0 {
		t.Fatalf("status=%s diagnostic=%q parent=%s children=%d requests=%d", status, diagnostic, parent, children, requests)
	}
}
