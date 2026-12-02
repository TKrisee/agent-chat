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
	for _, decision := range []string{"approved", "denied", "noop", "recovery", "review-interrupted", "answer-interrupted", "answer-fenced"} {
		t.Run(decision, func(t *testing.T) {
			scenario := decision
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
					if scenario == "noop" || scenario == "recovery" || scenario == "review-interrupted" {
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
					if scenario == "review-interrupted" {
						return runtimeapi.Result{}, errors.New("review completion was not observed")
					}
					if scenario == "recovery" {
						if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
							return runtimeapi.Result{}, err
						}
						if _, err := insertUncertainHoldDecisionFixtureJob(s, req.ProjectID, ""); err != nil {
							return runtimeapi.Result{}, err
						}
					}
					if len(req.LocalHoldDecisionRefs) != 1 || len(req.Context) != 1 || strings.Contains(req.Context[0].Text, "PRIVATE HOLD") {
						return runtimeapi.Result{}, fmt.Errorf("review received unexpected context: %+v", req.Context)
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Project: req.ProjectID, Title: "Route scoped audit", Body: "Can Desktop Support perform the scoped read-only audit?", ReplyTo: req.LocalHoldDecisionRefs[0]}}}, nil
				case runtimeapi.LocalHoldAnswerAssessmentKind:
					if scenario == "answer-fenced" {
						t.Error("ran answer assessment despite a substantive same-owner fence")
						return runtimeapi.Result{}, nil
					}
					if scenario == "answer-interrupted" {
						return runtimeapi.Result{}, errors.New("assessment completion was not observed")
					}
					if req.AgentID == root || len(req.Context) != 1 || !strings.Contains(req.Context[0].Text, "Operator decision note: ") || strings.Contains(req.Context[0].Text, "PRIVATE HOLD") {
						return runtimeapi.Result{}, fmt.Errorf("assessment received unexpected context: %+v", req.Context)
					}
					text := req.Context[0].Text
					if strings.Contains(text, "Operator denied") && strings.HasSuffix(text, "Desktop Support declined access.") {
						return runtimeapi.Result{Text: "Access was declined. Keep the existing constraint and obtain an authorized disposition before considering hold clearance."}, nil
					}
					if strings.Contains(text, "Operator approved") && strings.HasSuffix(text, "Read-only export only if retained.") {
						return runtimeapi.Result{Text: "The answer identifies a conditional export. Retention and separate hold clearance are still required."}, nil
					}
					return runtimeapi.Result{}, fmt.Errorf("assessment lost the scope of the exact answer")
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
			if scenario == "review-interrupted" {
				exerciseLocalHoldDecisionRecovery(t, s, true)
				assertInterruptedLocalHoldHasIndependentResolution(t, s, runtimeapi.LocalHoldDecisionReviewKind)
				return
			}
			if scenario == "recovery" {
				exerciseLocalHoldDecisionRecovery(t, s, false)
				// The unrelated callbacks stay fenced until after Root delivers
				// the question. Clear the fixture fences for the answer test.
				result, err := s.db.Exec(`UPDATE jobs SET status='completed' WHERE kind='approval_denied' AND status='uncertain'`)
				if err != nil {
					t.Fatal(err)
				}
				n, err := result.RowsAffected()
				if err != nil || n != 2 {
					t.Fatalf("unrelated callbacks remained uncertain: count=%d err=%v", n, err)
				}
				decision = "approved"
			}
			if scenario == "answer-interrupted" || scenario == "answer-fenced" {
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
			note := "Read-only export only if retained."
			prerequisite := "Retention and separate hold clearance are still required."
			if decision == "denied" {
				note = "Desktop Support declined access."
				prerequisite = "obtain an authorized disposition before considering hold clearance."
			}
			var otherJob string
			if scenario == "answer-fenced" {
				otherTask := newID()
				otherJob = newID()
				if err := s.write(func(tx *sql.Tx) error {
					if _, err := tx.Exec(`INSERT INTO tasks SELECT ?,'protected','Unrelated prior work','blocked',po_id FROM projects WHERE id='protected'`, otherTask); err != nil {
						return err
					}
					var owner string
					if err := tx.QueryRow(`SELECT po_id FROM projects WHERE id='protected'`).Scan(&owner); err != nil {
						return err
					}
					source := newID()
					if err := addMessage(tx, source, "service", owner, "system", "Earlier independent work.", "protected", otherTask); err != nil {
						return err
					}
					_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
					 SELECT ?,j.agent_id,j.project_id,?,?,'po_followup','uncertain',j.request,j.next_at
					 FROM task_holds h JOIN jobs j ON j.id=h.job_id WHERE h.status='active'`, otherJob, otherTask, source)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			operatorAnswer := `{"decision":"` + decision + `","note":"` + note + `"}`
			req := httptest.NewRequest("POST", "/", strings.NewReader(operatorAnswer))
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
			if scenario == "answer-fenced" {
				assertFencedAnswerDoesNotParkHold(t, s, approval, otherJob)
				return
			}
			if scenario == "answer-interrupted" {
				assertInterruptedLocalHoldHasIndependentResolution(t, s, runtimeapi.LocalHoldAnswerAssessmentKind)
				return
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE sender='operator' AND recipient=(SELECT po_id FROM projects WHERE id='protected') AND role='operator'`).Scan(&privateAfter); err != nil || privateAfter != privateBefore {
				t.Fatalf("decision changed private operator inputs: %d → %d (%v)", privateBefore, privateAfter, err)
			}
			var held, turns, visible, leaks int
			if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM task_holds WHERE status='active'),(SELECT count(*) FROM jobs WHERE kind IN ('approval_approved','approval_denied') AND task_id IN (SELECT task_id FROM task_holds WHERE status='active')),(SELECT count(*) FROM messages WHERE (sender='operator' AND recipient='root' AND text LIKE 'Operator %') OR (sender='service' AND role='system' AND recipient=(SELECT po_id FROM projects WHERE id='protected') AND text LIKE 'Informational operator decision;%')),(SELECT count(*) FROM approvals WHERE title LIKE '%PRIVATE HOLD%' OR body LIKE '%PRIVATE HOLD%')+(SELECT count(*) FROM messages WHERE text LIKE '%INCIDENTAL PRIVATE OUTPUT%')+(SELECT count(*) FROM jobs WHERE kind='task_blocked' AND CAST(result AS TEXT) LIKE '%INCIDENTAL PRIVATE OUTPUT%')`).Scan(&held, &turns, &visible, &leaks); err != nil {
				t.Fatal(err)
			}
			if held != 1 || turns != 0 || visible != 2 || leaks != 0 {
				t.Fatalf("hold=%d turns=%d visible=%d leaks=%d", held, turns, visible, leaks)
			}
			{
				replay := httptest.NewRequest("POST", "/", strings.NewReader(operatorAnswer))
				replay.Header.Set("Content-Type", "application/json")
				replay.SetPathValue("id", approval)
				replayed := httptest.NewRecorder()
				s.decideApproval(replayed, replay)
				if replayed.Code != 200 {
					t.Fatalf("answer replay=%d %s", replayed.Code, replayed.Body.String())
				}
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM local_hold_answer_assessments WHERE assessment_id IS NOT NULL`)
				var assessments, matched, afterHold, released, notices int
				if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM local_hold_answer_assessments),
				 (SELECT count(*) FROM local_hold_answer_assessments x JOIN messages answer ON answer.id=x.answer_id
				  JOIN messages assessment ON assessment.id=x.assessment_id JOIN jobs j ON j.id=x.job_id
				  WHERE x.approval_id=? AND j.source_id=answer.id AND j.agent_id=assessment.sender AND assessment.recipient='root'
				    AND answer.text LIKE ? AND assessment.text LIKE ? AND j.status='completed'),
				 (SELECT count(*) FROM task_holds WHERE status='active'),
				 (SELECT count(*) FROM po_followups f JOIN task_holds h ON h.job_id=f.trigger_id),
				 (SELECT count(*) FROM messages WHERE sender='service' AND recipient='operator' AND room_id='dm:operator:root' AND text='The project owner sent Root an assessment of your answer. The hold remains active. Release requires a separate valid basis.')`,
					approval, "%"+note, "%"+prerequisite).Scan(&assessments, &matched, &afterHold, &released, &notices); err != nil || assessments != 1 || matched != 1 || afterHold != 1 || released != 0 || notices != 1 {
					t.Fatalf("assessment=%d matched=%d active=%d release=%d notices=%d err=%v", assessments, matched, afterHold, released, notices, err)
				}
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

// Model a fenced PO approval callback in the same project but outside the held task.
func insertUncertainHoldDecisionFixtureJob(s *Service, project, task string) (string, error) {
	id, source := newID(), newID()
	err := s.write(func(tx *sql.Tx) error {
		var po string
		if err := tx.QueryRow(`SELECT po_id FROM projects WHERE id=?`, project).Scan(&po); err != nil {
			return err
		}
		kind := "po_followup"
		if task == "" {
			kind = "approval_denied"
			task = newID()
			if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,?,'Another approval','blocked',?)`, task, project, po); err != nil {
				return err
			}
		}
		if err := addMessage(tx, source, operator, po, "operator", "Fixture approval callback.", project, task); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
            VALUES(?,?,?,?,?,?,'uncertain','{}',0)`, id, po, project, task, source, kind)
		return err
	})
	return id, err
}

func exerciseLocalHoldDecisionRecovery(t *testing.T, s *Service, interrupted bool) {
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
	if !interrupted {
		if _, err := insertUncertainHoldDecisionFixtureJob(s, project, ""); err != nil {
			t.Fatal(err)
		}
		blocked, err := insertUncertainHoldDecisionFixtureJob(s, project, task)
		if err != nil {
			t.Fatal(err)
		}
		if code, body := post(); code != 409 {
			t.Fatalf("same-task uncertainty allowed review: %d %s", code, body)
		}
		if _, err = s.db.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, blocked); err != nil {
			t.Fatal(err)
		}
	}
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
	if interrupted {
		return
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

func assertInterruptedLocalHoldHasIndependentResolution(t *testing.T, s *Service, kind string) {
	t.Helper()
	waitProjectPlanCount(t, s, 1, fmt.Sprintf(`SELECT count(*) FROM jobs WHERE kind='%s' AND status='uncertain'`, kind))
	var task, project, id string
	var notices, held int
	if err := s.db.QueryRow(`SELECT j.id,j.task_id,j.project_id,
	 (SELECT count(*) FROM messages WHERE task_id=j.task_id AND sender='service' AND recipient='operator' AND room_id='dm:operator:root' AND text LIKE '%ended without a verified result.%'),
	 (SELECT count(*) FROM task_holds WHERE task_id=j.task_id AND status='active')
	 FROM jobs j WHERE kind=? AND status='uncertain'`, kind).Scan(&id, &task, &project, &notices, &held); err != nil || notices != 1 || held != 1 {
		t.Fatalf("interrupted status: notices=%d active=%d err=%v", notices, held, err)
	}
	uncertain := newID()
	if _, err := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
	 SELECT ?,h.po_id,j.project_id,j.task_id,j.source_id,'po_followup','uncertain',j.request,j.next_at FROM jobs j
	 JOIN task_holds h ON h.task_id=j.task_id AND h.status='active' WHERE j.id=?`, uncertain, id); err != nil {
		t.Fatal(err)
	}
	const note = "A separate authorized and verified resolution is now available."
	if code := postOperatorHold(s, task, project, note, newID()); code != 409 {
		t.Fatalf("substantive uncertain job did not retain the fence: %d", code)
	}
	if _, err := s.db.Exec(`UPDATE jobs SET status='completed' WHERE id=?`, uncertain); err != nil {
		t.Fatal(err)
	}
	if code := postOperatorHold(s, task, project, note, newID()); code != 202 {
		t.Fatalf("independent hold resolution was wedged by the interrupted read-only turn: %d", code)
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&status); err != nil || status != "uncertain" {
		t.Fatalf("review journal no longer records uncertainty: %s %v", status, err)
	}
}

func assertFencedAnswerDoesNotParkHold(t *testing.T, s *Service, approval, otherJob string) {
	t.Helper()
	var id, task, project, status string
	var notices, attempts int
	if err := s.db.QueryRow(`SELECT j.id,j.task_id,j.project_id,j.status,
	 (SELECT count(*) FROM messages m WHERE m.task_id=j.task_id AND m.room_id='dm:operator:root' AND m.sender='service' AND text LIKE '%separate uncertain job still fences that owner%'),
	 (SELECT count(*) FROM job_attempt_timing WHERE job_id=j.id)
	 FROM local_hold_answer_assessments a JOIN jobs j ON j.id=a.job_id WHERE a.approval_id=?
	 AND j.diagnostic LIKE '%answer assessment did not run.%' AND a.assessment_id IS NULL`,
		approval).Scan(&id, &task, &project, &status, &notices, &attempts); err != nil || status != "completed" || notices != 1 || attempts != 0 {
		t.Fatalf("fenced assessment status=%s notices=%d attempts=%d err=%v", status, notices, attempts, err)
	}
	// An existing pending interpretation from before separate uncertainty was
	// observed still cannot veto the operator's independently authorized release.
	if _, err := s.db.Exec(`UPDATE jobs SET status='pending',next_at=9223372036854775807 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if code := postOperatorHold(s, task, project, "Separately verified evidence now resolves this hold.", newID()); code != 202 {
		t.Fatalf("pending informational assessment wedged the hold: %d", code)
	}
	var infoStatus, fenceStatus string
	if err := s.db.QueryRow(`SELECT (SELECT status FROM jobs WHERE id=?),(SELECT status FROM jobs WHERE id=?)`,
		id, otherJob).Scan(&infoStatus, &fenceStatus); err != nil || infoStatus != "completed" || fenceStatus != "uncertain" {
		t.Fatalf("stale informational job=%s other job=%s err=%v", infoStatus, fenceStatus, err)
	}
}
