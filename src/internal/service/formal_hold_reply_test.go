package service

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestExactFormalHoldDecisionFromOrdinaryReply(t *testing.T) {
	for _, test := range []struct {
		name, text, state  string
		resume, assessment bool
	}{
		{"approve", "I APPROVE THIS REQUEST!!", "approved", true, false},
		{"deny", "Deny.", "denied", false, false},
		{"conditional", "I approve this request if the evidence checks out.", "pending", false, true},
		{"question", "Approve?", "pending", false, true},
		{"stale", "Approve", "pending", false, false},
		{"blocked", "Approve", "pending", false, false},
		{"informational", "Approve", "pending", false, true},
		{"lookalike", "Approve", "pending", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, task, po, _ := continuationFixture(t)
			defer s.Close()
			assignment := activeAssignment(t, s, task, po)
			completeBacklogStep(t, s, assignment, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "hold_task", Project: "alpha", Recipient: root, Body: "Get the operator's exact decision.",
			}}})
			wake := claimBacklogStep(t, s, "task_blocked")
			completeBacklogStep(t, s, wake, runtimeapi.Result{Actions: []runtimeapi.Action{{
				Type: "request_approval", Project: "alpha", Title: "Run the scoped fixture", Body: "Resume the original read-only fixture only.",
			}}})
			var card, question string
			if err := s.db.QueryRow(`SELECT a.id,d.message_id FROM root_hold_approvals h
				JOIN approvals a ON a.id=h.approval_id JOIN approval_deliveries d ON d.approval_id=a.id
				WHERE h.hold_job_id=? AND a.task_id=?`, assignment.ID, task).Scan(&card, &question); err != nil {
				t.Fatal(err)
			}
			if err := s.write(func(tx *sql.Tx) error {
				switch test.name {
				case "stale":
					_, err := tx.Exec(`UPDATE task_holds SET status='resolved' WHERE job_id=?`, assignment.ID)
					return err
				case "blocked":
					_, err := tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Separate pending gate','Unrelated decision','pending')`, newID(), task, po)
					return err
				case "informational":
					if _, err := tx.Exec(`DELETE FROM root_hold_approvals WHERE approval_id=?`, card); err != nil {
						return err
					}
					progress := newID()
					if err := addMessage(tx, progress, po, root, "po", "Request the operator's information about this hold.", "alpha", task); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO task_local_holds(job_id) VALUES(?)`, assignment.ID); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO po_progress_notes(message_id) VALUES(?)`, progress); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO po_explicit_progress(message_id) VALUES(?)`, progress); err != nil {
						return err
					}
					_, err := tx.Exec(`INSERT INTO local_hold_operator_approvals(approval_id,hold_job_id,progress_id) VALUES(?,?,?)`, card, assignment.ID, progress)
					return err
				case "lookalike":
					var err error
					question, err = cloneFormalReplyCardText(tx, question)
					return err
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			id := newID()
			post := func(id string) int {
				t.Helper()
				r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":%q}`, id, question, test.text)))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				s.Handler(nil).ServeHTTP(w, r)
				if w.Code >= 400 {
					t.Log(w.Body.String())
				}
				return w.Code
			}
			if got := post(id); got != http.StatusCreated {
				t.Fatalf("quoted reply status: %d", got)
			}
			if got := post(id); got != http.StatusOK {
				t.Fatalf("idempotent reply status: %d", got)
			}
			if test.resume || test.state == "denied" {
				button := httptest.NewRequest(http.MethodPost, "/api/approvals/"+card, strings.NewReader(fmt.Sprintf(`{"decision":%q}`, test.state)))
				button.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				s.Handler(nil).ServeHTTP(w, button)
				if w.Code != http.StatusOK {
					t.Fatalf("card replay status: %d %s", w.Code, w.Body)
				}
				if got := post(newID()); got != http.StatusCreated {
					t.Fatalf("ordinary reply to decided card status: %d", got)
				}
			}
			var status, hold, phase string
			var rootJobs, wakes, assessments int
			if err := s.db.QueryRow(`SELECT a.status,h.status,t.status,
				(SELECT count(*) FROM jobs j JOIN message_replies q ON q.message_id=j.source_id
				 WHERE j.kind='operator_message' AND j.agent_id='root' AND q.parent_id=? AND q.message_id=?),
				(SELECT count(*) FROM po_followups f WHERE f.trigger_id=h.job_id AND f.note_id IS NOT NULL),
				(SELECT count(*) FROM quoted_hold_answer_assessments r WHERE r.question_id=?)
				FROM approvals a JOIN task_holds h ON h.job_id=? JOIN tasks t ON t.id=h.task_id WHERE a.id=?`,
				question, id, question, assignment.ID, card).Scan(&status, &hold, &phase, &rootJobs, &wakes, &assessments); err != nil {
				t.Fatal(err)
			}
			if status != test.state || rootJobs != 1 || (assessments == 1) != test.assessment || (wakes == 1) != test.resume || wakes > 1 {
				t.Fatalf("decision=%s ordinary Root jobs=%d PO wakes=%d assessments=%d", status, rootJobs, wakes, assessments)
			}
			if test.resume {
				if hold != "resolved" || phase != "assigned" {
					t.Fatalf("formal decision did not resume old phase: hold=%s phase=%s", hold, phase)
				}
				continued := claimBacklogStep(t, s, "po_followup")
				if continued.Agent != po || continued.Task != task || !strings.Contains(continued.Request.Instructions, "already been resolved") {
					t.Fatalf("wrong resumed owner/phase: %s %s", continued.Agent, continued.Task)
				}
			} else if phase != "blocked" || test.name != "stale" && hold != "active" {
				t.Fatalf("original work was changed: hold=%s phase=%s", hold, phase)
			}
		})
	}
}

func cloneFormalReplyCardText(tx *sql.Tx, question string) (string, error) {
	var project, task, text string
	if err := tx.QueryRow(`SELECT project_id,task_id,text FROM messages WHERE id=?`, question).Scan(&project, &task, &text); err != nil {
		return "", err
	}
	id := newID()
	return id, addMessage(tx, id, root, operator, "root", text, project, task)
}
