package service

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPlanRetirementCorrectionPreservesAcceptedEvidence(t *testing.T) {
	t.Run("correction", func(t *testing.T) { testPlanRetirementWithEvidence(t, false) })
	t.Run("ordinary", func(t *testing.T) { testPlanRetirementWithEvidence(t, true) })
}

func testPlanRetirementWithEvidence(t *testing.T, ordinary bool) {
	s := openTest(t, t.TempDir())
	var workers, corrections atomic.Int32
	var recordedInformationalTurn atomic.Bool
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "retirement", Title: "Authorized task", Body: "Complete the authorized fixture."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Evidence-Worker"}, {Type: "queue_work_item", Recipient: "Evidence-Worker", Title: "Accepted evidence", Body: "Produce the authorized artifact.", PlanKey: "evidence"}, {Type: "queue_work_item", Title: "Obsolete item", Body: "Previously proposed work.", PlanKey: "obsolete", PlanBlockedReason: "Awaiting a prerequisite."}}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			workers.Add(1)
			path := filepath.Join(req.Workspace, "evidence.txt")
			if err := os.WriteFile(path, []byte("accepted evidence"), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			return runtimeapi.Result{Text: "Evidence produced.", Attachments: []runtimeapi.Attachment{{Path: path, Name: "evidence.txt", MediaType: "text/plain"}}}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted the evidence."}}}, nil
		case "po_followup":
			if ordinary && corrections.Load() > 0 {
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "The authorized scope is complete with the accepted evidence."}}}, nil
			}
			if req.PlanRetirementOnly {
				if err := s.write(func(tx *sql.Tx) error {
					j := job{ID: req.ID, Project: req.ProjectID, Task: req.TaskID, Agent: req.AgentID}
					if err := tx.QueryRow(`SELECT source_id FROM jobs WHERE id=?`, j.ID).Scan(&j.Source); err != nil {
						return err
					}
					if _, err := tx.Exec(`SAVEPOINT unbound_informational`); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at)
					 VALUES(?,?,?,?,'po_hold_answer_assessment','uncertain',X'7B7D',0)`, newID(), j.Agent, j.Project, j.Source); err != nil {
						return err
					}
					bound, current, err := planRetirementCorrectionCurrent(tx, j)
					if err != nil || !bound || current {
						t.Errorf("unbound uncertainty: bound=%v current=%v err=%v", bound, current, err)
					}
					_, err = tx.Exec(`ROLLBACK TO unbound_informational; RELEASE unbound_informational`)
					return err
				}); err != nil {
					return runtimeapi.Result{}, err
				}
			}
			if req.PlanRetirementOnly || ordinary {
				corrections.Add(1)
				if len(req.PlanRetirementRows) != 1 {
					t.Errorf("offered rows=%d", len(req.PlanRetirementRows))
					return runtimeapi.Result{}, nil
				}
				actions := []runtimeapi.Action{{Type: "retire_plan_row", PlanPredecessor: req.PlanRetirementRows[0].Reference, Body: "This unadmitted item is obsolete; accepted evidence covers the needed scope."}}
				if !ordinary {
					actions = append(actions, runtimeapi.Action{Type: "report", Body: "The authorized scope is complete with the accepted evidence."})
				}
				return runtimeapi.Result{Actions: actions}, nil
			}
			if recordedInformationalTurn.CompareAndSwap(false, true) {
				if err := s.write(func(tx *sql.Tx) error {
					var hold string
					if err := tx.QueryRow(`SELECT j.id FROM jobs j JOIN direct_root_assignments d ON d.assignment_id=j.source_id AND d.task_id=j.task_id
					 WHERE j.task_id=? AND j.kind='assignment'`, req.TaskID).Scan(&hold); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status)
					 SELECT j.id,j.task_id,j.project_id,j.agent_id,'assigned',j.source_id,j.source_id,'resolved' FROM jobs j WHERE j.id=?;
					 INSERT INTO task_local_holds VALUES(?)`, hold, hold); err != nil {
						return err
					}
					return seedUncertainInformationalAssessment(tx, hold)
				}); err != nil {
					return runtimeapi.Result{}, err
				}
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "The authorized scope is complete."}}}, nil
		}
		return runtimeapi.Result{Text: "Recorded."}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the retirement fixture and complete its scope.")
	var task, failed string
	if ordinary {
		waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks WHERE project_id='retirement' AND status='completed'`)
		if err := s.db.QueryRow(`SELECT id FROM tasks WHERE project_id='retirement' AND title='Authorized task'`).Scan(&task); err != nil {
			t.Fatal(err)
		}
	} else {
		waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='po_followup' AND diagnostic='invalid runtime result: assignment plan has unfinished or blocked items'`)
		if err := s.db.QueryRow(`SELECT task_id,id FROM jobs WHERE kind='po_followup' AND diagnostic=?`, planReportRejection).Scan(&task, &failed); err != nil {
			t.Fatal(err)
		}
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='completed'`, task)
	var retired, attachments int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_plan_row_retirements`).Scan(&retired); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM accepted_task_reports a JOIN message_attachments m ON m.message_id=a.message_id JOIN po_work_items i ON i.child_task_id=a.task_id WHERE i.parent_task_id=?`, task).Scan(&attachments); err != nil {
		t.Fatal(err)
	}
	if retired != 1 || workers.Load() != 1 || corrections.Load() != 1 || attachments < 1 {
		t.Fatalf("retired=%d workers=%d corrections=%d attachments=%d", retired, workers.Load(), corrections.Load(), attachments)
	}
	var notices int
	if err := s.db.QueryRow(`SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.task_id=? AND m.recipient='root' AND m.text LIKE 'Retired unadmitted plan row %'`, task).Scan(&notices); err != nil || notices != 1 {
		t.Fatalf("retirement progress=%d err=%v", notices, err)
	}
	var plan, key string
	if err := s.db.QueryRow(`SELECT r.plan_job_id,r.item_key FROM po_assignment_plan_rows r JOIN po_plan_row_retirements x ON x.plan_job_id=r.plan_job_id AND x.ordinal=r.ordinal`).Scan(&plan, &key); err != nil {
		t.Fatal(err)
	}
	var status, child, childStatus string
	if err := s.db.QueryRow(effectivePlanDependency, plan, key).Scan(&status, &child, &childStatus); err != nil {
		t.Fatal(err)
	}
	if status != "blocked" || child != "" || childStatus == "completed" {
		t.Fatalf("retired dependency incorrectly satisfied: %s %s %s", status, child, childStatus)
	}
	if !ordinary {
		var informational int
		if err := s.db.QueryRow(`SELECT count(*) FROM jobs j JOIN local_hold_answer_assessments a ON a.job_id=j.id WHERE j.task_id=? AND j.status='uncertain'`, task).Scan(&informational); err != nil || informational != 1 {
			t.Fatalf("informational uncertainty changed: count=%d err=%v", informational, err)
		}
		if err := s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := s.db.QueryRow(`SELECT count(*) FROM po_plan_retirement_corrections WHERE failed_job_id=?`, failed).Scan(&count); err != nil || count != 1 {
			t.Fatalf("correction markers=%d err=%v", count, err)
		}
	}
}

func TestPlanRetirementNoDecisionStaysBlocked(t *testing.T) {
	s := openTest(t, t.TempDir())
	var corrections atomic.Int32
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "no-decision", Title: "Original", Body: "Perform the fixture."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Evidence-Worker"}, {Type: "queue_work_item", Recipient: "Evidence-Worker", Title: "Evidence", Body: "Produce evidence.", PlanKey: "evidence"}, {Type: "queue_work_item", Title: "Old", Body: "Old scope.", PlanKey: "old", PlanBlockedReason: "Need a prerequisite."}}}, nil
		case "work":
			return runtimeapi.Result{Text: "Evidence."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted."}}}, nil
		case "po_followup":
			if req.PlanRetirementOnly {
				corrections.Add(1)
				if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Body: "The old item still needs a decision."}}}, nil
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Complete."}}}, nil
		}
		return runtimeapi.Result{Text: "Recorded."}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the fixture and perform its scope.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_plan_retirement_corrections c JOIN jobs j ON j.source_id=c.source_id WHERE j.status='completed' AND COALESCE(j.diagnostic,'')=''`)
	if err := s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	var blocked, markers, progress int
	if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM tasks WHERE project_id='no-decision' AND status='blocked'),(SELECT count(*) FROM po_plan_retirement_corrections),(SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.text='The old item still needs a decision.')`).Scan(&blocked, &markers, &progress); err != nil {
		t.Fatal(err)
	}
	if blocked != 1 || markers != 1 || progress != 1 || corrections.Load() != 1 {
		t.Fatalf("blocked=%d markers=%d progress=%d corrections=%d", blocked, markers, progress, corrections.Load())
	}
	if err := s.write(func(tx *sql.Tx) error {
		raw, err := scanJob(tx.QueryRow(`SELECT ` + jobColumns + ` FROM jobs WHERE source_id=(SELECT source_id FROM po_plan_retirement_corrections LIMIT 1)`))
		if err != nil {
			return err
		}
		if err = raw.decodeRequest(); err != nil {
			return err
		}
		j := raw.job
		var sender, role string
		if err := tx.QueryRow(`SELECT sender,role FROM messages WHERE id=?`, j.Source).Scan(&sender, &role); err != nil {
			return err
		}
		if sender != "service" || role != "system" {
			t.Fatalf("correction attribution %s/%s", sender, role)
		}
		bound, current, err := planRetirementCorrectionCurrent(tx, j)
		if err != nil || !bound || !current {
			t.Fatalf("baseline bound=%v current=%v err=%v", bound, current, err)
		}
		if len(j.Request.PlanRetirementRows) != 1 {
			t.Fatalf("offered rows=%d", len(j.Request.PlanRetirementRows))
		}
		if _, err = tx.Exec(`SAVEPOINT retirement_without_report`); err != nil {
			return err
		}
		owner, err := getAgent(tx, j.Agent)
		if err != nil {
			return err
		}
		err = s.applyPlanRetirementCorrection(tx, j, owner, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "retire_plan_row", PlanPredecessor: j.Request.PlanRetirementRows[0].Reference, Body: "No longer needed."}}}, nil)
		if err == nil {
			t.Fatal("retirement without final report was accepted")
		}
		if _, err = tx.Exec(`ROLLBACK TO retirement_without_report`); err != nil {
			return err
		}
		if _, err = tx.Exec(`RELEASE retirement_without_report`); err != nil {
			return err
		}
		for _, v := range []struct {
			name, sql string
			args      []any
		}{
			{"owner", `UPDATE projects SET po_id='root' WHERE id=?`, []any{j.Project}},
			{"goal", `INSERT INTO project_goals(project_id,objective,status) VALUES(?,'changed','active')`, []any{j.Project}},
			{"approval", `INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status) VALUES(?,?,?,?, 'decision','pending','pending')`, []any{newID(), j.Project, j.Task, j.Agent}},
			{"child-running", `UPDATE jobs SET status='running' WHERE id=(SELECT w.id FROM jobs w JOIN po_work_items i ON i.child_task_id=w.task_id WHERE i.parent_task_id=? AND w.kind='work' LIMIT 1)`, []any{j.Task}},
			{"child-uncertain", `UPDATE jobs SET status='uncertain' WHERE id=(SELECT w.id FROM jobs w JOIN po_work_items i ON i.child_task_id=w.task_id WHERE i.parent_task_id=? AND w.kind='work' LIMIT 1)`, []any{j.Task}},
			{"unlinked", `DELETE FROM po_plan_retirement_corrections WHERE source_id=?`, []any{j.Source}},
		} {
			if _, err = tx.Exec(`SAVEPOINT retirement_negative`); err != nil {
				return err
			}
			if _, err = tx.Exec(v.sql, v.args...); err != nil {
				return err
			}
			_, current, err = planRetirementCorrectionCurrent(tx, j)
			if err != nil || current {
				t.Fatalf("%s current=%v err=%v", v.name, current, err)
			}
			if _, err = tx.Exec(`ROLLBACK TO retirement_negative`); err != nil {
				return err
			}
			if _, err = tx.Exec(`RELEASE retirement_negative`); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPlanRetirementRejectsUnresolvedDependent(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	j := activeAssignment(t, s, task, po)
	target := runtimeapi.Action{Type: "queue_work_item", Title: "Old", PlanKey: "old"}
	dependent := runtimeapi.Action{Type: "queue_work_item", Title: "Dependent", PlanKey: "dependent", DependsOn: []string{"old"}}
	h1, err := planActionFingerprint(target)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := planActionFingerprint(dependent)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"text":"","actions":[{"type":"queue_work_item","project":"","title":"Old","body":"","recipient":"","plan_key":"old"},{"type":"queue_work_item","project":"","title":"Dependent","body":"","recipient":"","plan_key":"dependent","depends_on":["old"]}],"attachments":[]}`)
	if err = s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE jobs SET result=? WHERE id=?`, payload, j.ID); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO po_assignment_plans(job_id,parent_task_id,project_id) VALUES(?,?,'alpha')`, j.ID, task); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status) VALUES(?,0,'old',0,?,'blocked'),(?,1,'dependent',1,?,'pending')`, j.ID, h1, j.ID, h2); e != nil {
			return e
		}
		blocked, e := planRowHasLiveDependents(tx, task, "alpha", j.ID, "old", 0)
		if e != nil {
			return e
		}
		if !blocked {
			t.Fatal("live dependent not detected")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPlanRetirementRejectsTrackedRows(t *testing.T) {
	for _, a := range []runtimeapi.Action{{Type: "queue_work_item", ExternalIssueSource: "linear"}, {Type: "queue_work_item", ExternalIssueID: "INL-1"}, {Type: "queue_work_item", ExternalIssueRole: "implementation"}} {
		if untrackedRetirementAction(a) {
			t.Fatalf("tracked action offered: %+v", a)
		}
	}
}
