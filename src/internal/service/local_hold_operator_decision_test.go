package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestProtectedLocalHoldAsksFromExplicitProgressWithoutReleasing(t *testing.T) {
	for _, decision := range []string{"approved", "denied", "noop", "recovery"} {
		t.Run(decision, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "protected", Title: "Scoped work", Body: "Perform authorized work."}}}, nil
				case "assignment":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report_progress", Body: "Please choose whether the access audit is available."}}}, nil
				case "po_followup":
					if err := s.write(func(tx *sql.Tx) error {
						return addMessage(tx, newID(), operator, req.AgentID, "operator", "PRIVATE HOLD INPUT", req.ProjectID, req.TaskID)
					}); err != nil {
						return runtimeapi.Result{}, err
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Body: "PRIVATE HOLD REASON"}}}, nil
				case "task_blocked":
					if len(req.LocalHoldDecisionRefs) != 1 {
						t.Errorf("offered references=%d", len(req.LocalHoldDecisionRefs))
						return runtimeapi.Result{}, nil
					}
					for _, m := range req.Context {
						if strings.Contains(m.Text, "PRIVATE HOLD") {
							t.Error("private hold context leaked to Root")
						}
					}
					if decision == "noop" || decision == "recovery" {
						return runtimeapi.Result{Text: "No decision selected."}, nil
					}
					if err := s.write(func(tx *sql.Tx) error {
						raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, req.ID))
						if err != nil {
							return err
						}
						if err = raw.decodeRequest(); err != nil {
							return err
						}
						a := runtimeapi.Action{Type: "request_approval", Project: req.ProjectID, Title: "Access audit", Body: "Is the scoped access audit available?", ReplyTo: req.LocalHoldDecisionRefs[0]}
						foreign := a
						foreign.ReplyTo = newID()
						if err = s.requestLocalHoldOperatorDecision(tx, raw.job, foreign); !errors.Is(err, errWorkflow) {
							return fmt.Errorf("foreign source accepted: %v", err)
						}
						if _, err = tx.Exec(`SAVEPOINT stale_decision`); err != nil {
							return err
						}
						if _, err = tx.Exec(`INSERT INTO project_goals(project_id,objective,status) VALUES(?,'changed','active')`, req.ProjectID); err != nil {
							return err
						}
						if err = s.requestLocalHoldOperatorDecision(tx, raw.job, a); !errors.Is(err, errWorkflow) {
							return fmt.Errorf("stale goal accepted: %v", err)
						}
						if _, err = tx.Exec(`ROLLBACK TO stale_decision`); err != nil {
							return err
						}
						if _, err = tx.Exec(`RELEASE stale_decision`); err != nil {
							return err
						}
						if _, err = tx.Exec(`SAVEPOINT prior_hold`); err != nil {
							return err
						}
						var held, assignment, po string
						if err = tx.QueryRow(`SELECT job_id,assignment_id,po_id FROM task_holds WHERE task_id=? AND status='active'`, req.TaskID).Scan(&held, &assignment, &po); err != nil {
							return err
						}
						old, note := newID(), newID()
						if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) SELECT ?,agent_id,project_id,task_id,source_id,'synthetic_prior','completed',request,next_at FROM jobs WHERE id=?`, old, held); err != nil {
							return err
						}
						if _, err = tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,note_id,review_id,root_source_id,root_message_id,status) SELECT ?,task_id,project_id,po_id,phase,assignment_id,note_id,review_id,root_source_id,root_message_id,'resolved' FROM task_holds WHERE job_id=?`, old, held); err != nil {
							return err
						}
						if err = addMessage(tx, note, root, po, "root", "Prior hold resolved.", req.ProjectID, req.TaskID); err != nil {
							return err
						}
						if _, err = tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id) VALUES(?,?,1,'assigned',?)`, note, old, assignment); err != nil {
							return err
						}
						offer := req
						offer.LocalHoldDecisionRefs = nil
						if err = offerLocalHoldDecisionRefs(tx, &offer); err != nil {
							return err
						}
						if len(offer.LocalHoldDecisionRefs) != 0 {
							return fmt.Errorf("pre-resolution progress was offered")
						}
						if err = s.requestLocalHoldOperatorDecision(tx, raw.job, a); !errors.Is(err, errWorkflow) {
							return fmt.Errorf("pre-resolution progress was accepted: %v", err)
						}
						if _, err = tx.Exec(`ROLLBACK TO prior_hold`); err != nil {
							return err
						}
						_, err = tx.Exec(`RELEASE prior_hold`)
						return err
					}); err != nil {
						return runtimeapi.Result{}, err
					}
					return runtimeapi.Result{Text: "INCIDENTAL PRIVATE OUTPUT", Actions: []runtimeapi.Action{{Type: "request_approval", Project: req.ProjectID, Title: "Access audit", Body: "Is the scoped access audit available?", ReplyTo: req.LocalHoldDecisionRefs[0]}}}, nil
				case runtimeapi.LocalHoldDecisionReviewKind:
					if len(req.LocalHoldDecisionRefs) != 1 || len(req.Context) != 1 || strings.Contains(req.Context[0].Text, "PRIVATE HOLD") {
						return runtimeapi.Result{}, fmt.Errorf("review received unexpected context: %+v", req.Context)
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Project: req.ProjectID, Title: "Route scoped audit", Body: "Can Desktop Support perform the scoped read-only audit?", ReplyTo: req.LocalHoldDecisionRefs[0]}}}, nil
				}
				return runtimeapi.Result{Text: "No action."}, nil
			})
			stop := runTest(t, s, runner)
			defer stop()
			sendProjectPlanRequest(t, s, "Create the project and perform the scoped work.")
			if decision == "noop" {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='task_blocked' AND status='completed'`)
				var holds, questions int
				if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM task_holds WHERE status='active'),(SELECT count(*) FROM local_hold_operator_approvals)`).Scan(&holds, &questions); err != nil || holds != 1 || questions != 0 {
					t.Fatalf("holds=%d questions=%d err=%v", holds, questions, err)
				}
				return
			}
			if decision == "recovery" {
				exerciseLocalHoldDecisionRecovery(t, s)
				decision = "approved"
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM local_hold_operator_approvals`)
			var approval string
			if err := s.db.QueryRow(`SELECT approval_id FROM local_hold_operator_approvals`).Scan(&approval); err != nil {
				t.Fatal(err)
			}
			var delivered string
			if err := s.db.QueryRow(`SELECT m.text FROM approval_deliveries d JOIN messages m ON m.id=d.message_id WHERE d.approval_id=?`, approval).Scan(&delivered); err != nil || !strings.HasPrefix(delivered, "Root requests your decision:") || strings.Contains(delivered, "PRIVATE HOLD") {
				t.Fatalf("delivery attribution or privacy mismatch: %v", err)
			}
			req := httptest.NewRequest("POST", "/", strings.NewReader(`{"decision":"`+decision+`","note":"Recorded."}`))
			var privateBefore, privateAfter int
			if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE sender='operator' AND recipient=(SELECT po_id FROM projects WHERE id='protected') AND role='operator'`).Scan(&privateBefore); err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.SetPathValue("id", approval)
			w := httptest.NewRecorder()
			s.decideApproval(w, req)
			if w.Code != 200 {
				t.Fatalf("decision=%d %s", w.Code, w.Body.String())
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE sender='operator' AND recipient=(SELECT po_id FROM projects WHERE id='protected') AND role='operator'`).Scan(&privateAfter); err != nil || privateAfter != privateBefore {
				t.Fatalf("decision changed private operator inputs: %d → %d (%v)", privateBefore, privateAfter, err)
			}
			var held, turns, visible, leaks int
			if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM task_holds WHERE status='active'),(SELECT count(*) FROM jobs WHERE kind IN ('approval_approved','approval_denied')),(SELECT count(*) FROM messages WHERE (sender='operator' AND recipient='root' AND text LIKE 'Operator %') OR (sender='service' AND role='system' AND recipient=(SELECT po_id FROM projects WHERE id='protected') AND text LIKE 'Informational operator decision;%')),(SELECT count(*) FROM approvals WHERE title LIKE '%PRIVATE HOLD%' OR body LIKE '%PRIVATE HOLD%')+(SELECT count(*) FROM messages WHERE text LIKE '%INCIDENTAL PRIVATE OUTPUT%')+(SELECT count(*) FROM jobs WHERE kind='task_blocked' AND CAST(result AS TEXT) LIKE '%INCIDENTAL PRIVATE OUTPUT%')`).Scan(&held, &turns, &visible, &leaks); err != nil {
				t.Fatal(err)
			}
			if held != 1 || turns != 0 || visible != 2 || leaks != 0 {
				t.Fatalf("hold=%d turns=%d visible=%d leaks=%d", held, turns, visible, leaks)
			}
			if err := s.write(func(tx *sql.Tx) error {
				raw, err := scanJob(tx.QueryRow(`SELECT ` + jobColumns + ` FROM jobs WHERE kind='task_blocked' AND agent_id='root'`))
				if err != nil {
					return err
				}
				if err = raw.decodeRequest(); err != nil {
					return err
				}
				a := runtimeapi.Action{Type: "request_approval", Project: raw.Project, Title: "Access audit", Body: "Is the scoped access audit available?", ReplyTo: raw.Request.LocalHoldDecisionRefs[0]}
				if err = s.requestLocalHoldOperatorDecision(tx, raw.job, a); !errors.Is(err, errWorkflow) {
					return fmt.Errorf("duplicate decision accepted: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func exerciseLocalHoldDecisionRecovery(t *testing.T, s *Service) {
	t.Helper()
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='task_blocked' AND status='completed'`)
	var prior, project, task, hold, progress string
	var originalResult []byte
	if err := s.db.QueryRow(`SELECT j.id,j.project_id,j.task_id,x.hold_job_id,e.message_id,j.result
	 FROM jobs j JOIN task_local_supervisions x ON x.source_id=j.source_id
	 JOIN messages m ON m.task_id=j.task_id JOIN po_explicit_progress e ON e.message_id=m.id
	 WHERE j.kind='task_blocked'`).Scan(&prior, &project, &task, &hold, &progress, &originalResult); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"id": {newID()}, "hold": {hold}, "review": {prior}, "progress": {progress}, "project": {project}}
	post := func() (int, string) {
		r := httptest.NewRequest("POST", "/api/tasks/"+task+"/review-hold-decision", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	form.Set("progress", newID())
	if code, body := post(); code != 409 {
		t.Fatalf("foreign progress %d %s", code, body)
	}
	form.Set("progress", progress)
	code, body := post()
	if code != 202 {
		t.Fatalf("review %d %s", code, body)
	}
	if replayCode, replayBody := post(); replayCode != code || replayBody != body {
		t.Fatalf("replay %d %s, expected %d %s", replayCode, replayBody, code, body)
	}
	form.Set("id", newID())
	if code, body := post(); code != 409 {
		t.Fatalf("second review %d %s", code, body)
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM local_hold_operator_approvals`)
	var holds, old, question, jobs int
	if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM task_holds WHERE job_id=? AND status='active'),
	 (SELECT count(*) FROM jobs WHERE id=? AND result=? AND kind='task_blocked' AND status='completed'),
	 (SELECT count(*) FROM local_hold_operator_approvals a JOIN approval_deliveries d ON d.approval_id=a.approval_id JOIN messages m ON m.id=d.message_id
	  WHERE a.hold_job_id=? AND a.progress_id=? AND m.sender='root' AND m.recipient='operator' AND m.text LIKE '%scoped read-only audit%'),
	 (SELECT count(*) FROM jobs WHERE task_id=? AND kind IN ('task_blocked','root_hold_decision_review'))`,
		hold, prior, originalResult, hold, progress, task).Scan(&holds, &old, &question, &jobs); err != nil || holds != 1 || old != 1 || question != 1 || jobs != 2 {
		t.Fatalf("active=%d old=%d delivered=%d jobs=%d err=%v", holds, old, question, jobs, err)
	}
}
