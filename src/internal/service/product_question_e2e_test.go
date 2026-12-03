package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestProductQuestionRoutesAcceptedEvidenceWithoutBlockingIndependentWork(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if code := postBacklogIntake(f.s, newID(), "Complete the two separately scoped fixture checks."); code != 201 {
		t.Fatal(code)
	}
	rootTurn := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "delegate", Project: "alpha", Title: "Product question fixture", Body: "Review the candidate and continue the independent inventory under this assignment."},
	}})
	owner := claimBacklogStep(t, f.s, "assignment")
	completeBacklogStep(t, f.s, owner, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Candidate", Body: "Produce one candidate evidence file."},
	}})
	work, err := f.s.claim(map[string]bool{f.po: true})
	if err != nil || work == nil || work.Kind != "work" {
		t.Fatalf("candidate work: %v", err)
	}
	const content = "immutable product candidate evidence"
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		path := filepath.Join(req.Workspace, "candidate.txt")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			return runtimeapi.Result{}, err
		}
		return runtimeapi.Result{Text: "Prepared a candidate for product selection.", Attachments: []runtimeapi.Attachment{{Path: path, Name: "candidate.txt", MediaType: "text/plain"}}}, nil
	})
	if err = f.s.runJob(context.Background(), runner, *work); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		next, err := f.s.claim(map[string]bool{f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("PO review unavailable: %v", err)
		}
		if next.Kind == "review" && next.Task == work.Task {
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted the candidate evidence."},
			}})
			break
		}
		if next.Kind != "po_followup" {
			t.Fatalf("unexpected job: %s", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Await the candidate review."})
	}
	var report, file string
	if err = f.s.db.QueryRow(`SELECT a.message_id,link.attachment_id FROM accepted_task_reports a
   JOIN message_attachments link ON link.message_id=a.message_id WHERE a.task_id=?`, work.Task).Scan(&report, &file); err != nil {
		t.Fatal(err)
	}
	ask := claimBacklogStep(t, f.s, "po_followup")
	if !runtimeapi.ProductQuestionAllowed(ask.Request) || !strings.Contains(ask.Request.Instructions, report) || !strings.Contains(ask.Request.Instructions, file) {
		t.Fatal("ordinary PO planning did not offer accepted question evidence")
	}
	action := runtimeapi.Action{Type: runtimeapi.ProductQuestionAction, Project: "alpha", ReplyTo: report, Title: "Choose the candidate", Body: "Should the reviewed candidate use choice A or B?", ReferenceIDs: []string{file}}
	for _, invalid := range []runtimeapi.Action{
		{Type: runtimeapi.ProductQuestionAction, Project: "alpha", ReplyTo: work.Source, Title: action.Title, Body: action.Body},
		{Type: runtimeapi.ProductQuestionAction, Project: "foreign", ReplyTo: report, Title: action.Title, Body: action.Body},
		{Type: runtimeapi.ProductQuestionAction, Project: "alpha", ReplyTo: report, Title: action.Title, Body: action.Body, ReferenceIDs: []string{newID()}},
	} {
		if err := f.s.write(func(tx *sql.Tx) error {
			return f.s.requestProductQuestion(tx, ask, runtimeapi.Result{Actions: []runtimeapi.Action{invalid}}, nil)
		}); err == nil {
			t.Fatal("invalid receipt question was accepted")
		}
	}
	completeBacklogStep(t, f.s, ask, runtimeapi.Result{Actions: []runtimeapi.Action{action,
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent inventory", Body: "Read the separately authorized inventory without using the candidate."},
	}})
	var poSource string
	if err = f.s.db.QueryRow("SELECT po_message_id FROM po_product_questions WHERE report_id=?", report).Scan(&poSource); err != nil {
		t.Fatal(err)
	}
	relay, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
	if err != nil || relay == nil || relay.Kind != runtimeapi.RootWorkerQuestionKind || relay.Source != poSource {
		t.Fatalf("Root did not receive the exact PO question: %v", err)
	}
	forward := runtimeapi.Action{Type: runtimeapi.ForwardWorkerQuestionAction, Project: "alpha", ReplyTo: poSource}
	if err = f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE jobs SET diagnostic='superseded review' WHERE id=(SELECT job_id FROM accepted_task_reports WHERE message_id=?)`, report); e != nil {
			return e
		}
		manager, e := getAgent(tx, root)
		if e != nil {
			return e
		}
		return f.s.forwardWorkerQuestion(tx, manager, *relay, forward)
	}); err == nil {
		t.Fatal("stale receipt was forwarded")
	}
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_product_questions WHERE report_id=? AND root_message_id IS NOT NULL", report)
	completeBacklogStep(t, f.s, *relay, runtimeapi.Result{Actions: []runtimeapi.Action{forward}})
	var shown string
	if err = f.s.db.QueryRow(`SELECT q.root_message_id FROM po_product_questions q JOIN messages m ON m.id=q.root_message_id
  JOIN message_attachments f ON f.message_id=m.id AND f.attachment_id=?
  WHERE q.report_id=? AND m.sender='root' AND m.recipient='operator' AND m.task_id=? AND instr(m.text,?)>0`, file, report, owner.Task, action.Body).Scan(&shown); err != nil {
		t.Fatal(err)
	}
	dl := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(dl, httptest.NewRequest(http.MethodGet, "/api/attachments/"+file, nil))
	if dl.Code != 200 || dl.Body.String() != content {
		t.Fatalf("operator cannot read exact attachment: HTTP %d", dl.Code)
	}
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM approvals WHERE task_id=?", owner.Task)

	if err = f.s.write(func(tx *sql.Tx) error {
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		return f.s.applyAction(tx, po, ask, runtimeapi.Action{Type: "report", Recipient: root, Body: "Invalid premature closure."})
	}); err == nil {
		t.Fatal("unanswered question allowed parent closeout")
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		return guardPendingProductDependency(tx, owner.Task, runtimeapi.Action{ReferenceIDs: []string{file}}, nil)
	}); err == nil {
		t.Fatal("exact receipt-dependent work was not gated")
	}

	separate, err := f.s.claim(map[string]bool{f.po: true})
	if err != nil || separate == nil || separate.Kind != "work" || separate.Task == work.Task {
		t.Fatalf("independent child could not claim: %v", err)
	}
	started := false
	dry := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		return runtimeapi.Result{Text: "Independent inventory complete."}, nil
	})
	if err = f.s.runJob(context.Background(), dry, *separate); err != nil || !started {
		t.Fatalf("independent child did not start while awaiting answer: %v", err)
	}

	answer := newID()
	text := "Select B for the existing concept only."
	for _, id := range []string{answer, answer, newID()} {
		req := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":%q}`, id, shown, text)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, req)
		if w.Code != 201 && w.Code != 200 {
			t.Fatalf("quoted answer HTTP %d: %s", w.Code, w.Body.String())
		}
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_product_questions WHERE answer_id=? AND assessment_job_id IS NOT NULL", answer)
	var assessmentJob string
	if err = f.s.db.QueryRow("SELECT assessment_job_id FROM po_product_questions WHERE answer_id=?", answer).Scan(&assessmentJob); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		next, err := f.s.claim(map[string]bool{f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("PO answer assessment not claimable: %v", err)
		}
		if next.ID == assessmentJob {
			if next.Agent != f.po || next.Kind != runtimeapi.LocalHoldAnswerAssessmentKind || len(next.Request.Context) != 1 ||
				!strings.Contains(next.Request.Context[0].Text, text) || !strings.Contains(next.Request.Context[0].Text, answer) {
				t.Fatal("exact authenticated answer did not reach the originally appointed PO")
			}
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "The answer selects B for this candidate only."})
			break
		}
		if next.Kind == "review" {
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted independent progress."},
			}})
		} else if next.Kind == "po_followup" {
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Await the scoped answer."})
		} else {
			t.Fatalf("unexpected job %s", next.Kind)
		}
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_product_questions q JOIN messages m ON m.id=q.assessment_id
  JOIN message_replies edge ON edge.message_id=m.id AND edge.parent_id=q.po_message_id WHERE q.answer_id=? AND m.sender=? AND m.recipient='root'`, answer, f.po)
}
