package service

import (
	"bytes"
	"database/sql"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestQuotedHoldAnswerRoutesExactPOAssessment(t *testing.T) {
	for _, scenario := range []string{"new answer", "existing answer", "stale hold", "historical question", "attached answer"} {
		t.Run(scenario, func(t *testing.T) {
			s, task, po, _ := continuationFixture(t)
			defer s.Close()
			assignment := activeAssignment(t, s, task, po)
			completeBacklogStep(t, s, assignment, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Project: "alpha", Recipient: root, Body: "Obtain the operator choice."}}})
			wake := claimBacklogStep(t, s, "task_blocked")
			const ask = "Who may inspect the evidence, and which read-only scope applies?"
			completeBacklogStep(t, s, wake, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Project: "alpha", Title: "Designate access", Body: ask}}})
			var card, question string
			if err := s.db.QueryRow("SELECT a.id,d.message_id FROM approvals a JOIN approval_deliveries d ON d.approval_id=a.id WHERE a.task_id=?", task).Scan(&card, &question); err != nil {
				t.Fatal(err)
			}
			const answerText = "The registered validation owner may assess the archived evidence. Keep the original operation fenced."
			answerID := newID()
			post := func(id, parent, body string) int {
				t.Helper()
				r := httptest.NewRequest("POST", "/api/messages", strings.NewReader(fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":%q}`, id, parent, body)))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				s.Handler(nil).ServeHTTP(w, r)
				if w.Code >= 400 {
					t.Logf("HTTP %d: %s", w.Code, w.Body.String())
				}
				return w.Code
			}
			if scenario == "historical question" || scenario == "attached answer" {
				if scenario == "historical question" {
					if _, err := s.db.Exec("UPDATE task_holds SET status='resolved' WHERE job_id=?", assignment.ID); err != nil {
						t.Fatal(err)
					}
					if got := post(answerID, question, answerText); got != 201 {
						t.Fatalf("historical question reply HTTP %d", got)
					}
				} else {
					var payload bytes.Buffer
					mw := multipart.NewWriter(&payload)
					for key, value := range map[string]string{"id": answerID, "recipient": "root", "reply_to": question, "text": answerText} {
						if err := mw.WriteField(key, value); err != nil {
							t.Fatal(err)
						}
					}
					f, err := mw.CreateFormFile("files", "evidence.txt")
					if err != nil {
						t.Fatal(err)
					}
					if _, err = f.Write([]byte("Bounded evidence.")); err != nil {
						t.Fatal(err)
					}
					if err = mw.Close(); err != nil {
						t.Fatal(err)
					}
					r := httptest.NewRequest("POST", "/api/messages/upload", &payload)
					r.Header.Set("Content-Type", mw.FormDataContentType())
					w := httptest.NewRecorder()
					s.Handler(nil).ServeHTTP(w, r)
					if w.Code != 201 {
						t.Fatalf("attachment reply HTTP %d: %s", w.Code, w.Body.String())
					}
					waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM attachments WHERE message_id=?", answerID)
				}
				waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM jobs WHERE kind='operator_message' AND source_id=?", answerID)
				waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM message_replies WHERE message_id=? AND parent_id=?", answerID, question)
				waitProjectPlanCount(t, s, 0, "SELECT count(*) FROM quoted_hold_answer_assessments WHERE answer_id=?", answerID)
				return
			}

			if scenario == "existing answer" {
				if err := s.write(func(tx *sql.Tx) error {
					if err := addMessage(tx, answerID, operator, root, "operator", answerText, "", ""); err != nil {
						return err
					}
					_, err := tx.Exec("INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)", answerID, question)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if got := post(newID(), answerID, recoverQuotedHoldAnswer); got != 201 {
					t.Fatalf("recovery HTTP %d", got)
				}
				if got := post(newID(), answerID, recoverQuotedHoldAnswer); got != 201 {
					t.Fatalf("recovery replay HTTP %d", got)
				}
			} else {
				if got := post(answerID, question, answerText); got != 201 {
					t.Fatalf("answer HTTP %d", got)
				}
				if got := post(answerID, question, answerText); got != 200 {
					t.Fatalf("answer replay HTTP %d", got)
				}
				second := newID()
				if got := post(second, question, "A different answer."); got != 201 {
					t.Fatalf("changed answer HTTP %d", got)
				}
				waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM jobs WHERE kind='operator_message' AND source_id=?", second)
			}
			waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM quoted_hold_answer_assessments WHERE answer_id=? AND question_id=? AND hold_job_id=? AND approval_id=?", answerID, question, assignment.ID, card)
			rootJobs := 1
			if scenario == "existing answer" {
				rootJobs = 0
			}
			waitProjectPlanCount(t, s, rootJobs, "SELECT count(*) FROM jobs WHERE kind='operator_message' AND source_id=?", answerID)
			assessment := claimBacklogStep(t, s, runtimeapi.LocalHoldAnswerAssessmentKind)
			if assessment.Agent != po || assessment.Task != task || len(assessment.Request.Context) != 1 {
				t.Fatalf("unscoped assessment %s %s", assessment.Agent, assessment.Task)
			}
			for _, want := range []string{question, answerID, ask, answerText} {
				if !strings.Contains(assessment.Request.Context[0].Text, want) {
					t.Fatalf("missing exact evidence %q", want)
				}
			}
			if scenario == "stale hold" {
				if _, err := s.db.Exec("UPDATE task_holds SET status='resolved' WHERE job_id=?", assignment.ID); err != nil {
					t.Fatal(err)
				}
			}
			completeBacklogStep(t, s, assessment, runtimeapi.Result{Text: "The answer scopes evidence assessment and leaves the original effects uncertain."})
			if scenario == "stale hold" {
				waitProjectPlanCount(t, s, 0, "SELECT count(*) FROM quoted_hold_answer_assessments WHERE answer_id=? AND assessment_id IS NOT NULL", answerID)
				return
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM quoted_hold_answer_assessments r JOIN messages m ON m.id=r.assessment_id
    JOIN task_holds h ON h.job_id=r.hold_job_id JOIN approvals a ON a.id=r.approval_id
    WHERE r.answer_id=? AND h.status='active' AND a.status='pending' AND m.sender=? AND m.recipient='root' AND m.task_id=?`, answerID, po, task)
			// Ordinary Root replies still run. The later relay alone carries the
			// trusted PO result and has no ordinary operator action authority.
			var reportID string
			if err := s.db.QueryRow("SELECT assessment_id FROM quoted_hold_answer_assessments WHERE answer_id=?", answerID).Scan(&reportID); err != nil {
				t.Fatal(err)
			}
			var relay job
			for range 3 {
				next, err := s.claim(nil)
				if err != nil || next == nil {
					t.Fatalf("Root relay not claimed: %v", err)
				}
				if next.Kind == runtimeapi.LocalHoldAnswerAssessmentKind {
					relay = *next
					break
				}
				if next.Kind != "operator_message" {
					t.Fatalf("unexpected Root job kind %s", next.Kind)
				}
				completeBacklogStep(t, s, *next, runtimeapi.Result{Text: "Ordinary acknowledgement."})
			}
			if relay.Agent != root || relay.Task != task || len(relay.Request.Context) != 1 {
				t.Fatal("missing bounded Root relay")
			}
			for _, want := range []string{question, answerID, ask, answerText, reportID, "leaves the original effects uncertain"} {
				if !strings.Contains(relay.Request.Context[0].Text, want) {
					t.Fatalf("Root relay missing exact evidence %q", want)
				}
			}
			completeBacklogStep(t, s, relay, runtimeapi.Result{Text: "Root relayed the authorized scope and the remaining hold."})
			completeBacklogStep(t, s, assessment, runtimeapi.Result{Text: "Retried project owner completion."})
			completeBacklogStep(t, s, relay, runtimeapi.Result{Text: "Retried Root completion."})
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM quoted_hold_answer_relays r
				JOIN messages m ON m.id=r.output_id JOIN po_progress_notes p ON p.message_id=?
				WHERE r.assessment_job_id=? AND m.sender='root' AND m.recipient='operator' AND m.task_id=?`, reportID, assessment.ID, task)
			waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM task_holds WHERE job_id=? AND status='active'", assignment.ID)

		})
	}
}
