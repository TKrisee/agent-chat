package service

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestProductQuestionRecordsExistingResolution(t *testing.T) {
	t.Run("idempotent_readback", func(t *testing.T) { exerciseProductQuestion(t, "resolved_elsewhere") })
	t.Run("competing_reply", func(t *testing.T) { exerciseProductQuestion(t, "resolved_elsewhere_race") })
}

func exerciseProductQuestionResolution(t *testing.T, f fastHandoffE2E, ask job, shown, report, file string, raceAnswer bool) {
	t.Helper()
	if err := f.s.write(func(tx *sql.Tx) error {
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		return f.s.applyAction(tx, po, ask, runtimeapi.Action{Type: "request_approval", Project: "alpha", Title: "Unrelated same-parent choice", Body: "Choose a lighting direction for a different criterion."})
	}); err != nil {
		t.Fatal(err)
	}
	var approval string
	if err := f.s.db.QueryRow("SELECT id FROM approvals WHERE task_id=? AND status='pending'", ask.Task).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	if w := choiceRequest(f.s, http.MethodPost, "/api/approvals/"+approval, `{"decision":"approved","note":"Use A."}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var callback *job
	for range 4 {
		next, err := f.s.claim(map[string]bool{f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("expected real approval callback: %v", err)
		}
		if next.Kind == "approval_approved" {
			callback = next
			break
		}
		if next.Kind != "po_followup" || next.Task != ask.Task {
			t.Fatalf("unexpected job before callback: %s", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "The existing worker can continue independently."})
	}
	if callback == nil {
		t.Fatal("approval callback did not claim")
	}
	completeBacklogStep(t, f.s, *callback, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "report_progress", Recipient: root, Body: "The operator chose A in the approval.",
	}}})
	// This fixture deliberately reproduces legacy evidence: the authenticated
	// operator decision and callback exist even without a modern origin row.
	if _, err := f.s.db.Exec("DELETE FROM approval_origins WHERE approval_id=?", approval); err != nil {
		t.Fatal(err)
	}
	endpoint := "/api/product-questions/" + shown + "/resolve-elsewhere"
	payload := func(reportID, evidence, reason string) string {
		return fmt.Sprintf(`{"report_id":%q,"evidence_message_id":%q,"reason":%q}`, reportID, evidence, reason)
	}
	for _, invalid := range []string{payload(newID(), callback.Source, "same decision"), payload(report, shown, "same decision")} {
		if w := choiceRequest(f.s, http.MethodPost, endpoint, invalid); w.Code != 409 {
			t.Fatalf("invalid proof accepted: %d %s", w.Code, w.Body)
		}
	}
	valid := payload(report, callback.Source, "Presentation-only correspondence attestation.")
	requireSameWorkGate := func() {
		t.Helper()
		if err := f.s.write(func(tx *sql.Tx) error {
			return guardPendingProductDependency(tx, ask.Task, runtimeapi.Action{ReferenceIDs: []string{file}}, nil)
		}); err == nil {
			t.Fatal("the linked question's dependent work became eligible")
		}
		if err := f.s.write(func(tx *sql.Tx) error {
			waiting, err := waitingForProductQuestion(tx, ask)
			if err == nil && !waiting {
				return fmt.Errorf("question no longer explains the waiting task")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	requireSameWorkGate()

	foreign := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(valid))
	foreign.Header.Set("Content-Type", "application/json")
	foreign.Header.Set("Origin", "http://foreign.invalid")
	rejected := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(rejected, foreign)
	if rejected.Code != 403 {
		t.Fatalf("foreign origin: %d", rejected.Code)
	}
	if raceAnswer {
		results := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			results <- choiceRequest(f.s, http.MethodPost, "/api/messages", fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":"A real concurrent operator reply."}`, newID(), shown))
		}()
		maintenance := choiceRequest(f.s, http.MethodPost, endpoint, valid)
		answer := <-results
		if answer.Code != 201 || (maintenance.Code != 200 && maintenance.Code != 409) {
			t.Fatalf("competing dispositions: maintenance %d %s, answer %d %s", maintenance.Code, maintenance.Body, answer.Code, answer.Body)
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_product_questions WHERE root_message_id=? AND answer_id IS NOT NULL AND assessment_job_id IS NOT NULL", shown)
		recorded := 0
		if maintenance.Code == 200 {
			recorded = 1
		}
		waitProjectPlanCount(t, f.s, recorded, "SELECT count(*) FROM product_question_external_resolutions")

		return
	}
	jobs := stallCount(t, f.s, "SELECT count(*) FROM jobs")
	calls := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { calls <- choiceRequest(f.s, http.MethodPost, endpoint, valid) }()
	}
	first, retry := <-calls, <-calls
	if first.Code != 200 || retry.Code != 200 || first.Body.String() != retry.Body.String() {
		t.Fatalf("idempotent link: %d %s / %d %s", first.Code, first.Body, retry.Code, retry.Body)
	}
	if w := choiceRequest(f.s, http.MethodPost, endpoint, payload(report, callback.Source, "Different reason")); w.Code != 409 {
		t.Fatalf("conflicting changes accepted: %d", w.Code)
	}
	exact := "SELECT count(*) FROM product_question_external_resolutions r JOIN po_product_questions q ON q.po_message_id=r.question_id JOIN messages n ON n.id=r.notice_id JOIN message_replies edge ON edge.message_id=n.id WHERE q.root_message_id=? AND edge.parent_id=q.root_message_id AND q.answer_id IS NULL AND q.assessment_job_id IS NULL AND q.assessment_id IS NULL AND n.room_id='dm:operator:root' AND n.sender='service' AND n.role='system' AND r.evidence_message_id=?"
	waitProjectPlanCount(t, f.s, 1, exact, shown, callback.Source)
	waitProjectPlanCount(t, f.s, jobs, "SELECT count(*) FROM jobs")

	pending := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
	if pending.Code != 200 || strings.Contains(pending.Body.String(), shown) {
		t.Fatalf("resolved question remained pending: %d %s", pending.Code, pending.Body)
	}
	state := choiceRequest(f.s, http.MethodGet, "/api/state", "")
	jq := exec.Command("jq", "-e", "--arg", "id", shown, `.messages | any(.[]; .id==$id and .product_question_status=="resolved_elsewhere")`)
	jq.Stdin = strings.NewReader(state.Body.String())
	if out, err := jq.CombinedOutput(); state.Code != 200 || err != nil {
		t.Fatalf("visible resolution status: %d %v %s", state.Code, err, out)
	}
	requireSameWorkGate()
	if w := choiceRequest(f.s, http.MethodPost, "/api/messages", fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":"A real later operator reply."}`, newID(), shown)); w.Code != 201 {
		t.Fatalf("presentation annotation interrupted normal authenticated answer: %d %s", w.Code, w.Body)
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_product_questions WHERE root_message_id=? AND answer_id IS NOT NULL AND assessment_job_id IS NOT NULL", shown)

	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='assigned'", ask.Task)
}
