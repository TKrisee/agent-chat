package service

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestUnsupportedHostDoesNotOfferOrDispatchRetainedCheckout(t *testing.T) {
	if runtimeapi.RetainedCheckoutHostSupported {
		t.Skip("requires a host without the retained checkout sandbox")
	}
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	if err := s.write(func(tx *sql.Tx) error {
		req := runtimeapi.Request{AgentID: po, TaskID: task, ProjectID: "alpha", RetainedCheckoutApproval: true}
		if err := offerRetainedCheckoutProposal(tx, &req); err != nil {
			return err
		}
		if req.RetainedCheckoutApproval {
			t.Error("an unsupported host still offered a typed retained checkout")
		}
		if err := s.freezeRetainedCheckout(tx, newID(), "alpha", po, task, runtimeapi.RetainedCheckoutScope{}); err == nil || !strings.Contains(err.Error(), "macOS only") {
			t.Errorf("unsupported approval freeze returned %v", err)
		}
		if err := s.queueRetainedCheckout(tx, retainedCheckoutIntent{}); err == nil || !strings.Contains(err.Error(), "macOS only") {
			t.Errorf("unsupported dispatch returned %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/approvals/"+newID()+"/associate-retained-checkout", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	result := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(result, req)
	if result.Code != http.StatusConflict || !strings.Contains(result.Body.String(), "macOS only") {
		t.Fatalf("unsupported legacy binding returned %d: %s", result.Code, result.Body.String())
	}
}
