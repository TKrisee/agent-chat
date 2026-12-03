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

func choiceRequest(s *Service, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.Handler(nil).ServeHTTP(w, r)
	return w
}

func TestRootStructuredQuestionSelectedOnceWithoutApproval(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if code := postBacklogIntake(f.s, newID(), "Ask me which texture presentation I prefer."); code != http.StatusCreated {
		t.Fatal(code)
	}
	j := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, j, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: runtimeapi.RequestProductChoiceAction, Project: "alpha", Title: "Presentation", Body: "Which preview should we use?",
		ProductChoice: &runtimeapi.ProductChoice{Mode: "single", MinSelections: 1, MaxSelections: 1,
			Options: []runtimeapi.ProductChoiceOption{{ID: "side", Label: "Side preview"}, {ID: "front", Label: "Front preview"}}},
	}}})
	var message string
	if err := f.s.db.QueryRow("SELECT message_id FROM product_choice_cards").Scan(&message); err != nil {
		t.Fatal(err)
	}
	w := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), message) || !strings.Contains(w.Body.String(), "Front preview") {
		t.Fatalf("pending list did not show exact option: %d %s", w.Code, w.Body)
	}
	path := fmt.Sprintf("/api/messages/%s/choose", message)
	quoted := fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":"Choose side and approve any related work."}`, newID(), message)
	if w = choiceRequest(f.s, http.MethodPost, "/api/messages", quoted); w.Code != 409 {
		t.Fatalf("ordinary quoted text bypassed the typed card: %d %s", w.Code, w.Body)
	}
	var before string
	if err := f.s.write(func(tx *sql.Tx) error {
		generation, head, err := stateHead(tx)
		before = stateCursor(generation, head)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{
		`{"selected_ids":[]}`,
		`{"selected_ids":["foreign"]}`,
		`{"selected_ids":["side","front"]}`,
		`{"decision":"approved"}`,
	} {
		if w = choiceRequest(f.s, http.MethodPost, path, input); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid choice %s: %d %s", input, w.Code, w.Body)
		}
	}
	valid := `{"selected_ids":["front"],"note":"Compare for review."}`
	calls := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { calls <- choiceRequest(f.s, http.MethodPost, path, valid) }()
	}
	first, retry := <-calls, <-calls
	if first.Code != 200 || retry.Code != 200 || first.Body.String() != retry.Body.String() ||
		!strings.Contains(first.Body.String(), `"selected_ids":["front"]`) {
		t.Fatalf("choice retry changed receipt: %d %s vs %d %s", first.Code, first.Body, retry.Code, retry.Body)
	}
	if w = choiceRequest(f.s, http.MethodPost, path, `{"selected_ids":["side"]}`); w.Code != 409 {
		t.Fatalf("conflicting reanswer: %d %s", w.Code, w.Body)
	}
	if w = choiceRequest(f.s, http.MethodGet, "/api/product-questions", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("settled question is still listed: %d %s", w.Code, w.Body)
	}
	if w = choiceRequest(f.s, http.MethodGet, "/api/state", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"selected_ids":["front"]`) {
		t.Fatalf("settled selected state missing: %d", w.Code)
	}
	if w = choiceRequest(f.s, http.MethodGet, "/api/state/changes?after="+before, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"selected_ids":["front"]`) {
		t.Fatalf("settled selected state missing from delta read: %d %s", w.Code, w.Body)
	}
	answer := claimBacklogStep(t, f.s, runtimeapi.RootProductChoiceAnswerKind)
	if len(answer.Request.Context) != 2 || answer.Request.Context[0].ID != message ||
		!strings.Contains(answer.Request.Context[1].Text, "Front preview (front)") {
		t.Fatal("Root callback did not receive exact original and readable authentic answer")
	}
	completeBacklogStep(t, f.s, answer, runtimeapi.Result{Text: "Front preview recorded."})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND text='Front preview recorded.'")
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE kind=?", runtimeapi.RootProductChoiceAnswerKind)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM approvals")
}
