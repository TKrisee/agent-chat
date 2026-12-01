package service

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestTechnicalHoldClassificationRequiresEligibleUnprotectedPO(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		offered, protected, technical bool
		want                          bool
	}{
		{"opt in", true, false, true, true},
		{"ordinary hold", true, false, false, false},
		{"not offered", false, false, true, false},
		{"private input", true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, task, po, _ := continuationFixture(t)
			defer s.Close()
			j := activeAssignment(t, s, task, po)
			j.Request.TechnicalHoldSelection = tc.offered
			if tc.protected {
				if err := s.write(func(tx *sql.Tx) error {
					return addMessage(tx, newID(), operator, po, "operator", "Private instruction", "alpha", task)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.complete(j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Body: "Waiting for technical evidence.", TechnicalHold: tc.technical}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := s.db.QueryRow(`SELECT count(*) FROM po_technical_holds WHERE job_id=?`, j.ID).Scan(&n); err != nil || (n == 1) != tc.want {
				t.Fatalf("technical marker count=%d want=%v err=%v", n, tc.want, err)
			}
		})
	}
}

func TestTechnicalHoldEvidenceReachesOwningPO(t *testing.T) {
	for _, mode := range []string{"report", "assessment", "remain", "transient"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			var assignments, investigations atomic.Int32
			withheld := make(chan struct{}, 1)
			var transientAttempt atomic.Bool
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "technical", Title: "Original", Body: "Execute the authorized scope."}}}, nil
				case "assignment":
					if assignments.Add(1) == 1 {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Body: "Waiting for technical evidence.", TechnicalHold: true}}}, nil
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Evidence-Worker"}, {Type: "queue_work_item", Recipient: "Evidence-Worker", Title: "Evidence", Body: "Gather independent evidence.", PlanKey: "evidence"}}}, nil
				case "work":
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					return runtimeapi.Result{Text: "Evidence gathered."}, nil
				case "review":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted evidence."}}}, nil
				case "po_followup":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Linked technical evidence."}}}, nil
				case "task_blocked":
					if mode == "report" {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: req.ProjectID, Title: "Distinct evidence", Body: "Gather independent evidence."}}}, nil
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "investigate_hold", Project: req.ProjectID, Task: req.TaskID, Body: "Assess the blocker."}}}, nil
				case "po_hold_investigation":
					investigations.Add(1)
					if !req.AllowTechnicalHoldResolution {
						return runtimeapi.Result{Text: "The evidence is available."}, nil
					}
					if mode == "transient" && transientAttempt.CompareAndSwap(false, true) {
						if _, err := s.db.Exec(`UPDATE jobs SET status='uncertain' WHERE id=(SELECT hold_job_id FROM po_technical_hold_reviews WHERE source_id=(SELECT source_id FROM jobs WHERE id=?))`, req.ID); err != nil {
							return runtimeapi.Result{}, err
						}
						err := runtimeapi.StartThroughGate(ctx, func() error { t.Error("transiently fenced review started"); return nil })
						withheld <- struct{}{}
						return runtimeapi.Result{}, err
					}
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					if mode == "remain" {
						return runtimeapi.Result{Text: "The blocker remains."}, nil
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "resolve_hold", Project: req.ProjectID, Task: req.TaskID, Body: "The technical blocker is resolved."}}}, nil
				}
				return runtimeapi.Result{Text: "No additional action."}, nil
			})
			stop := runTest(t, s, runner)
			defer stop()
			sendProjectPlanRequest(t, s, "Create the technical project and execute the authorized scope.")
			if mode == "transient" {
				select {
				case <-withheld:
				case <-time.After(12 * time.Second):
					t.Fatal("review was not fenced")
				}
				if _, err := s.db.Exec(`UPDATE jobs SET status='completed' WHERE id=(SELECT hold_job_id FROM po_technical_hold_reviews)`); err != nil {
					t.Fatal(err)
				}
				s.signal()
			}
			if mode == "remain" {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs j JOIN po_technical_hold_reviews x ON x.source_id=j.source_id WHERE j.kind='po_hold_investigation' AND j.status='completed'`)
				var source, task, project, po, review string
				if err := s.db.QueryRow(`SELECT j.source_id,j.task_id,j.project_id,j.agent_id,j.id FROM jobs j JOIN po_technical_hold_reviews x ON x.source_id=j.source_id`).Scan(&source, &task, &project, &po, &review); err != nil {
					t.Fatal(err)
				}
				if err := s.write(func(tx *sql.Tx) error {
					current, err := s.technicalHoldReviewCurrent(tx, source, task, project, po, review)
					if err != nil || !current {
						t.Fatalf("current=%v err=%v", current, err)
					}
					for _, mutation := range []struct {
						name, sql string
						args      []any
					}{
						{"goal", `INSERT INTO project_goals(project_id,objective,status) VALUES(?, 'changed', 'active')`, []any{project}},
						{"owner", `UPDATE projects SET po_id='root' WHERE id=?`, []any{project}},
						{"approval", `INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status) VALUES(?,?,?,?, 'decision', 'pending', 'pending')`, []any{newID(), project, task, po}},
						{"uncertain", `UPDATE jobs SET status='uncertain' WHERE id=(SELECT hold_job_id FROM po_technical_hold_reviews WHERE source_id=?)`, []any{source}},
						{"unlinked", `DELETE FROM po_technical_hold_reviews WHERE source_id=?`, []any{source}},
					} {
						if _, err = tx.Exec(`SAVEPOINT negative`); err != nil {
							return err
						}
						if _, err = tx.Exec(mutation.sql, mutation.args...); err != nil {
							return err
						}
						current, err = s.technicalHoldReviewCurrent(tx, source, task, project, po, review)
						if err != nil || current {
							t.Fatalf("%s current=%v err=%v", mutation.name, current, err)
						}
						if _, err = tx.Exec(`ROLLBACK TO negative`); err != nil {
							return err
						}
						if _, err = tx.Exec(`RELEASE negative`); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				var held int
				if err := s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, task).Scan(&held); err != nil || held != 1 {
					t.Fatalf("held=%d err=%v", held, err)
				}
			} else {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM task_holds h JOIN po_technical_holds t ON t.job_id=h.job_id WHERE h.status='resolved'`)
			}
			if err := s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			if err := s.write(func(tx *sql.Tx) error { return s.reconcileProjectWakes(tx, "technical") }); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := s.db.QueryRow(`SELECT count(*) FROM po_technical_hold_reviews`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("review markers=%d: %v", n, err)
			}
			if investigations.Load() < 1 {
				t.Fatal("no PO review executed")
			}
		})
	}
}
