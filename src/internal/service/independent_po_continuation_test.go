package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestIndependentContinuationModesStartAndPreserveOldFence(t *testing.T) {
	f := newFastHandoffE2E(t)
	t.Cleanup(func() { _ = f.s.Close() })
	rootJob := newID()
	var assignmentJob, oldJob, parentFollow string
	want := map[string]string{}
	err := f.s.write(func(tx *sql.Tx) error {
		if e := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND agent_id=? AND kind='assignment'`, f.task, f.po).Scan(&assignmentJob); e != nil {
			return e
		}
		req := runtimeapi.Request{ID: assignmentJob, AgentID: f.po, Role: "po", ProjectID: "alpha", TaskID: f.task, Kind: "assignment", InitialProjectPlan: true, ReferenceSelection: true}
		b, e := json.Marshal(req)
		if e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, b, assignmentJob); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed',?,0)`, rootJob, f.priorOrigin, []byte("{}")); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision) VALUES(?,'alpha',?,?,?,?, 'active',?)`, f.task, f.po, rootJob, f.priorOrigin, f.priorAssignment, f.revision); e != nil {
			return e
		}
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		for idx := 0; idx < 7; idx++ {
			child, worker, input, receipt, work := newID(), newID(), newID(), newID(), newID()
			if _, e = tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, worker, fmt.Sprintf("Fixture-%d", idx)); e != nil {
				return e
			}
			status := "review"
			if idx == 0 || idx >= 5 {
				status = "blocked"
			}
			if idx == 2 {
				status = "accepted"
			}
			if _, e = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Fixture child',?,?)`, child, status, f.po); e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, f.task, child); e != nil {
				return e
			}
			if e = addMessage(tx, input, f.po, worker, "po", "Scoped assignment", "alpha", child); e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','completed',?,0)`, work, worker, child, input, []byte("{}")); e != nil {
				return e
			}
			if e = addMessage(tx, receipt, worker, f.po, "worker", "Scoped receipt", "alpha", child); e != nil {
				return e
			}
			if e = f.s.enqueue(tx, po, "alpha", child, receipt, "review", "Review receipt."); e != nil {
				return e
			}
			var review string
			if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='review'`, receipt).Scan(&review); e != nil {
				return e
			}
			if idx == 0 {
				oldJob = review
				if _, e = tx.Exec(`UPDATE jobs SET status='uncertain',diagnostic='fixture unknown' WHERE id=?`, review); e != nil {
					return e
				}
				continue
			}
			if _, e = tx.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, review); e != nil {
				return e
			}
			source := newID()
			if idx < 5 {
				if e = addMessage(tx, source, "service", f.po, "system", "Continue review.", "alpha", child); e != nil {
					return e
				}
				phase := "review"
				if idx == 2 {
					phase = "accepted"
				}
				if _, e = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,review_id) VALUES(?,?,1,?,?,?)`, source, review, phase, f.priorAssignment, receipt); e != nil {
					return e
				}
				if e = f.s.enqueue(tx, po, "alpha", child, source, "po_followup", "Continue exact review."); e != nil {
					return e
				}
				want[source] = phase
			} else {
				holdSource := newID()
				if e = addMessage(tx, holdSource, f.po, root, "po", "Fixture hold", "alpha", child); e != nil {
					return e
				}
				if _, e = tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,review_id,root_source_id,status) VALUES(?,?,'alpha',?,'review',?,?,?,'active')`, review, child, f.po, f.priorAssignment, receipt, holdSource); e != nil {
					return e
				}
				if e = addMessage(tx, source, root, f.po, "root", "Assess the hold.", "alpha", child); e != nil {
					return e
				}
				if _, e = tx.Exec(`INSERT INTO task_local_holds(job_id) VALUES(?)`, review); e != nil {
					return e
				}
				supervisor := newID()
				if e = addMessage(tx, supervisor, root, f.po, "root", "Supervise.", "alpha", child); e != nil {
					return e
				}
				if _, e = tx.Exec(`INSERT INTO task_local_supervisions(hold_job_id,source_id) VALUES(?,?)`, review, supervisor); e != nil {
					return e
				}
				if _, e = tx.Exec(`INSERT INTO local_hold_investigations(source_id,hold_job_id,supervisor_source_id) VALUES(?,?,?)`, source, review, supervisor); e != nil {
					return e
				}
				if e = f.s.enqueue(tx, po, "alpha", child, source, "po_hold_investigation", "Assess the hold."); e != nil {
					return e
				}
				want[source] = "hold"
			}
		}
		parentSource := newID()
		if e = addMessage(tx, parentSource, "service", f.po, "system", "Parent outcome", "alpha", f.task); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, parentSource, assignmentJob, f.priorAssignment); e != nil {
			return e
		}
		if e = f.s.enqueue(tx, po, "alpha", f.task, parentSource, "po_followup", "Parent outcome."); e != nil {
			return e
		}
		return tx.QueryRow(`SELECT id FROM jobs WHERE source_id=?`, parentSource).Scan(&parentFollow)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.write(func(tx *sql.Tx) error { return f.s.rehomeIndependentPOContinuations(tx, "alpha") }); err != nil {
		t.Fatal(err)
	}
	var count, oldBound, parentMoved int
	if err = f.s.db.QueryRow(`SELECT (SELECT count(*) FROM independent_po_continuation_workspaces),(SELECT count(*) FROM persistent_workspace_jobs WHERE job_id=?),(SELECT count(*) FROM independent_po_continuation_workspaces WHERE job_id=?)`, oldJob, parentFollow).Scan(&count, &oldBound, &parentMoved); err != nil {
		t.Fatal(err)
	}
	if count != 6 || oldBound != 1 || parentMoved != 0 {
		t.Fatalf("markers=%d old=%d parent=%d", count, oldBound, parentMoved)
	}
	starts := make(chan string, 6)
	fake := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		starts <- req.ID
		if req.Kind == "po_hold_investigation" {
			return runtimeapi.Result{Text: "Fixture assessment."}, nil
		}
		if req.ReportOnly {
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Fixture report."}}}, nil
		}
		var worker string
		for _, m := range req.Context {
			if m.Role == "worker" {
				worker = m.Sender
			}
		}
		return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: worker}, {Type: "report", Body: "Fixture report."}}}, nil
	})
	stop := runTest(t, f.s, fake)
	defer stop()
	for i := 0; i < 6; i++ {
		select {
		case <-starts:
		case <-time.After(12 * time.Second):
			t.Fatalf("only %d started", i)
		}
	}
	waitProjectPlanCount(t, f.s, 4, `SELECT count(*) FROM accepted_task_reports a JOIN independent_po_continuation_workspaces m ON m.job_id=a.job_id`)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM local_hold_investigations i JOIN jobs j ON j.source_id=i.source_id JOIN independent_po_continuation_workspaces m ON m.job_id=j.id WHERE i.assessment_id IS NOT NULL`)
	if err := f.s.write(func(tx *sql.Tx) error {
		if err := f.s.registerHoldAssessmentOutcomes(tx, "alpha"); err != nil {
			return err
		}
		return f.s.registerHoldAssessmentOutcomes(tx, "alpha")
	}); err != nil {
		t.Fatal(err)
	}
	var recorded, active int
	if err := f.s.db.QueryRow(`SELECT count(*),sum(CASE WHEN h.status='active' THEN 1 ELSE 0 END) FROM po_parent_outcome_events e JOIN jobs j ON j.id=e.job_id JOIN local_hold_investigations i ON i.source_id=j.source_id JOIN task_holds h ON h.job_id=i.hold_job_id WHERE j.kind='po_hold_investigation'`).Scan(&recorded, &active); err != nil || recorded != 2 || active != 2 {
		t.Fatalf("assessment events=%d active holds=%d: %v", recorded, active, err)
	}
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM po_parent_outcome_events WHERE job_id IN (SELECT j.id FROM jobs j JOIN local_hold_investigations i ON i.source_id=j.source_id)`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`UPDATE messages SET sender='root' WHERE id IN (SELECT assessment_id FROM local_hold_investigations WHERE assessment_id IS NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err = f.s.registerHoldAssessmentOutcomes(tx, "alpha"); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(`SELECT count(*) FROM po_parent_outcome_events e JOIN jobs j ON j.id=e.job_id WHERE j.kind='po_hold_investigation'`).Scan(&recorded); err != nil || recorded != 0 {
		t.Fatalf("foreign assessments registered=%d: %v", recorded, err)
	}
}
