package service

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestForwardedWorkerQuestionRelay(t *testing.T) {
	for _, path := range []string{"direct", "root-summary", "stopped", "wrong-relay", "distinct-uncertain-workspaces"} {
		t.Run(path, func(t *testing.T) {
			s, _, po, worker := continuationFixture(t)
			defer s.Close()
			const question = "Which layout should I use?"
			const answer = "Use the left layout. This is a question answer."
			source := newID()
			if err := s.write(func(tx *sql.Tx) error {
				if err := addMessage(tx, source, worker, po, "worker", question, "alpha", ""); err != nil {
					return err
				}
				a, err := getAgent(tx, po)
				if err != nil {
					return err
				}
				return s.enqueue(tx, a, "alpha", "", source, "review", "Review the worker message.")
			}); err != nil {
				t.Fatal(err)
			}
			forwarder := po
			if path == "root-summary" {
				forwarder = root
			}
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				if runtimeapi.WorkerQuestionConversation(req.Kind) && req.Workspace != s.workspace("_root") {
					return runtimeapi.Result{}, fmt.Errorf("question conversation uses project workspace %q", req.Workspace)
				}
				action := runtimeapi.Action{Type: runtimeapi.ForwardWorkerQuestionAction, Project: "alpha", ReplyTo: source}
				switch req.Kind {
				case "review":
					if forwarder == root {
						action.Recipient, action.Body = root, "Worker needs a layout selection."
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil
				case runtimeapi.RootWorkerQuestionKind:
					if len(req.Context) != 1 || req.Context[0].Sender != po || req.Context[0].ID == source {
						return runtimeapi.Result{}, fmt.Errorf("Root received more than PO's explicit summary")
					}
					action.ReplyTo, action.Body = req.Context[0].ID, "Which layout do you select?"
					return runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil
				case runtimeapi.POWorkerAnswerKind, runtimeapi.WorkerQuestionAnswerKind:
					if len(req.Context) != 2 || req.Context[0].ID != source || req.Context[1].Sender != operator || req.Context[1].Text != answer {
						return runtimeapi.Result{}, fmt.Errorf("incorrect exact evidence: %+v", req.Context)
					}
					if req.Kind == runtimeapi.POWorkerAnswerKind {
						if path == "wrong-relay" {
							return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: runtimeapi.RelayWorkerAnswerAction, Project: "alpha", Recipient: root, ReplyTo: source}}}, nil
						}
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: runtimeapi.RelayWorkerAnswerAction, Project: "alpha", Recipient: worker, ReplyTo: source}}}, nil
					}
					return runtimeapi.Result{Text: "I received the left layout selection."}, nil
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected dispatch %s", req.Kind)
				}
			})
			stop := runTest(t, s, runner)
			defer stop()
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM worker_question_forwards WHERE recipient_id='operator'`)
			var forward, immediate string
			if err := s.db.QueryRow(`SELECT message_id,source_message_id FROM worker_question_forwards WHERE recipient_id='operator'`).Scan(&forward, &immediate); err != nil {
				t.Fatal(err)
			}
			if (immediate != source) != (forwarder == root) {
				t.Fatal("wrong immediate forward provenance")
			}
			if path == "stopped" {
				if _, err := s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`); err != nil {
					t.Fatal(err)
				}
			}
			if path == "distinct-uncertain-workspaces" {
				if err := s.write(func(tx *sql.Tx) error {
					for _, agentID := range []string{po, worker} {
						agent, err := getAgent(tx, agentID)
						if err != nil {
							return err
						}
						source, old := newID(), newID()
						if err = addMessage(tx, source, root, agentID, "root", "Distinct previous work.", "alpha", ""); err != nil {
							return err
						}
						if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at)
							VALUES(?,?,'alpha',?,'work','uncertain',X'7B7D',0)`, old, agentID, source); err != nil {
							return err
						}
						if _, bound, err := s.bindPersistentWorkspace(tx, agent, "alpha", old); err != nil || !bound {
							return fmt.Errorf("expected distinct uncertain workspace binding: %v", err)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			reply := newID()
			post := func(id, recipient, replyTo string) int {
				t.Helper()
				var body bytes.Buffer
				form := multipart.NewWriter(&body)
				for k, v := range map[string]string{"id": id, "recipient": recipient, "text": answer, "reply_to": replyTo} {
					if err := form.WriteField(k, v); err != nil {
						t.Fatal(err)
					}
				}
				if err := form.Close(); err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &body)
				req.Header.Set("Content-Type", form.FormDataContentType())
				w := httptest.NewRecorder()
				s.Handler(nil).ServeHTTP(w, req)
				if w.Code >= 300 {
					t.Logf("reply status %d: %s", w.Code, w.Body)
				}
				return w.Code
			}
			if post(newID(), worker, forward) < 300 {
				t.Fatal("foreign reply room unexpectedly accepted")
			}
			for i := 0; i < 2; i++ {
				if post(reply, forwarder, forward) >= 300 {
					t.Fatal("reply rejected")
				}
			}
			status := "delivered"
			if path == "stopped" {
				status = "unavailable"
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM worker_question_answers WHERE unavailable='stopped' AND delivery_id IS NULL`)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs WHERE source_id=?`, reply)
			} else if path == "wrong-relay" {
				status = "unavailable"
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE source_id=? AND kind='po_worker_answer_relay' AND status IN ('completed','uncertain')`, reply)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs WHERE source_id=? AND agent_id=?`, reply, worker)
			} else {
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM messages WHERE sender=? AND recipient='operator' AND text='I received the left layout selection.'`, worker)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM worker_question_answers a JOIN messages delivery ON delivery.id=a.delivery_id
					JOIN message_replies q ON q.message_id=delivery.id
					WHERE a.source_id=? AND delivery.sender=? AND delivery.recipient=? AND delivery.text=? AND q.parent_id=?`, reply, po, worker, answer, source)
				waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM jobs WHERE source_id=? AND kind IN ('po_worker_answer_relay','worker_question_answer')`, reply)
				waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs WHERE source_id=? AND agent_id='root'`, reply)
				if path == "distinct-uncertain-workspaces" {
					waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM jobs j JOIN job_attempt_timing timing ON timing.job_id=j.id
						WHERE j.source_id=? AND j.kind IN ('po_worker_answer_relay','worker_question_answer') AND timing.invoked_at IS NOT NULL`, reply)
					waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs j JOIN persistent_workspace_jobs binding ON binding.job_id=j.id WHERE j.source_id=?`, reply)
					waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM jobs j JOIN persistent_workspace_jobs binding ON binding.job_id=j.id
						WHERE j.agent_id IN (?,?) AND j.status='uncertain' AND j.result IS NULL AND j.project_id='alpha'`, po, worker)
				}
			}
			w := httptest.NewRecorder()
			s.Handler(nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/state", nil))
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"forward_reply_status":"`+status+`"`) || !strings.Contains(w.Body.String(), `"forwarded_worker":"`+worker+`"`) {
				t.Fatalf("operator provenance or receipt missing: %d", w.Code)
			}
		})
	}
}
