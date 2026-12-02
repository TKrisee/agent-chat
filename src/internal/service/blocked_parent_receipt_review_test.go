package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestBlockedParentReviewOnlyAdmitsExactIndependentReceipt(t *testing.T) {
	for _, scenario := range []string{"exact", "unclassified fence", "additional uncertainty", "active hold", "pending approval", "newer receipt", "changed goal"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			parent, child, old, source, input, receipt := f.task, newID(), newID(), newID(), newID(), newID()
			rootJob := newID()
			var review string
			err := f.s.write(func(tx *sql.Tx) error {
				var assignment string
				if err := tx.QueryRow(`SELECT id FROM jobs WHERE task_id=? AND agent_id=? AND kind='assignment'`, parent, f.po).Scan(&assignment); err != nil {
					return err
				}
				req, err := json.Marshal(runtimeapi.Request{ID: assignment, AgentID: f.po, Role: "po", ProjectID: "alpha", TaskID: parent, Kind: "assignment", InitialProjectPlan: true, ReferenceSelection: true})
				if err != nil {
					return err
				}
				if _, err = tx.Exec(`UPDATE jobs SET request=? WHERE id=?`, req, assignment); err != nil {
					return err
				}
				if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed',X'7B7D',0)`, rootJob, f.priorOrigin); err != nil {
					return err
				}
				if _, err = tx.Exec(`INSERT INTO direct_root_assignments(task_id,project_id,po_id,root_job_id,origin_id,assignment_id,goal_status,goal_revision)
				 VALUES(?,'alpha',?,?,?,?,'active',?)`, parent, f.po, rootJob, f.priorOrigin, f.priorAssignment, f.revision); err != nil {
					return err
				}
				if _, err = tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Independent World receipt','review',?); INSERT INTO po_work_items VALUES(?,?)`, child, f.po, parent, child); err != nil {
					return err
				}
				if err = addMessage(tx, input, f.po, f.worker, "po", "Independent fixture scope.", "alpha", child); err != nil {
					return err
				}
				if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
				 VALUES(?,?,'alpha',?,?,'work','completed',X'7B7D',0)`, newID(), f.worker, child, input); err != nil {
					return err
				}
				if err = addMessage(tx, receipt, f.worker, f.po, "worker", "Exact saved fixture receipt.", "alpha", child); err != nil {
					return err
				}
				po, err := getAgent(tx, f.po)
				if err != nil {
					return err
				}
				if err = safeEnqueueReview(f.s, tx, po, child, receipt); err != nil {
					return err
				}
				if err = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='review'`, receipt).Scan(&review); err != nil {
					return err
				}
				if err = addMessage(tx, source, operator, f.po, "operator", "Separate previously denied work.", "alpha", parent); err != nil {
					return err
				}
				diagnostic := "Native output named an unavailable or out-of-workspace attachment; inspect the result before any new run."
				if scenario == "unclassified fence" {
					diagnostic = "Unknown execution."
				}
				if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at,diagnostic)
				 VALUES(?,?,'alpha',?,?,'approval_denied','uncertain',X'7B7D',0,?);
				 INSERT INTO persistent_workspace_jobs(job_id,project_id,agent_id,path)
				 SELECT ?,'alpha',?,path FROM persistent_workspace_jobs WHERE job_id=?;
				 UPDATE tasks SET status='blocked' WHERE id=?`, old, f.po, parent, source, diagnostic, old, f.po, review, parent); err != nil {
					return err
				}
				switch scenario {
				case "additional uncertainty":
					_, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at)
					 VALUES(?,?,'alpha',?,'po_evidence','uncertain',X'7B7D',0)`, newID(), f.po, source)
				case "active hold":
					_, err = tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status)
					 VALUES(?,?,'alpha',?,'assigned',?,?,'active')`, old, parent, f.po, f.priorAssignment, source)
				case "pending approval":
					_, err = tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decision','Separate decision','pending')`, newID(), parent, f.po)
				case "newer receipt":
					err = addMessage(tx, newID(), f.worker, f.po, "worker", "A later receipt.", "alpha", child)
				case "changed goal":
					_, err = tx.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID())
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = f.s.write(func(tx *sql.Tx) error { return f.s.rehomeIndependentReviews(tx, "alpha") }); err != nil {
				t.Fatal(err)
			}
			var bound, persistent bool
			if err = f.s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM independent_blocked_parent_reviews WHERE job_id=?),
			 EXISTS(SELECT 1 FROM persistent_workspace_jobs WHERE job_id=?)`, review, review).Scan(&bound, &persistent); err != nil || bound != (scenario == "exact") || persistent == bound {
				t.Fatalf("bound=%v original custody=%v err=%v", bound, persistent, err)
			}
			if scenario != "exact" {
				return
			}
			raw, err := scanJob(f.s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, review))
			if err != nil {
				t.Fatal(err)
			}
			if err = raw.decodeRequest(); err != nil {
				t.Fatal(err)
			}
			if !raw.Request.BlockedParentReceiptReview || len(raw.Request.Context) != 2 || raw.Request.Context[0].ID != input || raw.Request.Context[1].ID != receipt {
				t.Fatal("review did not retain the exact two saved messages")
			}
			if _, ready, err := f.s.prepareCleanWorkspace(raw.job); err != nil || !ready {
				t.Fatalf("clean workspace ready=%v err=%v", ready, err)
			}
			if _, err = f.s.db.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, review); err != nil {
				t.Fatal(err)
			}
			if err = f.s.startGate(context.Background(), raw.job, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			result := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted the independent receipt."}}}
			if err = f.s.complete(raw.job, result, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var accepted, deferred, parentTurns int
			read := func() {
				t.Helper()
				if err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM accepted_task_reports WHERE task_id=? AND job_id=?),
				 (SELECT count(*) FROM po_parent_outcome_events WHERE job_id=? AND delivered_source_id IS NULL),
				 (SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup')`, child, review, review, parent).Scan(&accepted, &deferred, &parentTurns); err != nil {
					t.Fatal(err)
				}
			}
			read()
			if accepted != 1 || deferred != 1 || parentTurns != 0 {
				t.Fatalf("accepted=%d deferred=%d parent turns=%d", accepted, deferred, parentTurns)
			}
			// Even a status change elsewhere cannot deliver the result while the
			// exact old job is still uncertain. A genuinely settled fence can.
			reconcile := func() {
				t.Helper()
				if err := f.s.write(func(tx *sql.Tx) error { return f.s.reconcileProjectWakes(tx, "alpha") }); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = f.s.db.Exec(`UPDATE tasks SET status='assigned' WHERE id=?`, parent); err != nil {
				t.Fatal(err)
			}
			reconcile()
			read()
			if deferred != 1 || parentTurns != 0 {
				t.Fatal("a parent wake bypassed the unsettled fence")
			}
			if _, err = f.s.db.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, old); err != nil {
				t.Fatal(err)
			}
			reconcile()
			reconcile()
			read()
			if deferred != 0 || parentTurns != 1 {
				t.Fatalf("settled fence deferred=%d parent turns=%d", deferred, parentTurns)
			}
		})
	}
}
