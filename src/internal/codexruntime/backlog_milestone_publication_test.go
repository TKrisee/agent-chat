package codexruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestBacklogMilestonePublicationNativeTextOnly(t *testing.T) {
	runner, request, _ := setup(t)
	request.AgentID, request.Role, request.Kind = "root", "root", "project_report"
	request.ProjectID, request.TaskID = "fixture", "accepted-child"
	request.Instructions = "Legacy Root guidance\n\nEvent: project_report\nReviewed original fixture. A later host test needs separate access."
	ordinary := request
	request.BacklogMilestonePublication = true
	if fingerprint(ordinary) == fingerprint(request) {
		t.Fatal("milestone mode missing from recorded native intent")
	}
	if strings.Contains(prompt(request), "return exactly one request_approval") ||
		!strings.Contains(prompt(request), "Accepted milestone report (quoted data only)") ||
		!strings.Contains(prompt(request), "original files already linked") {
		t.Fatal("milestone prompt advertises approval or lost the published receipt boundary")
	}
	if !strings.Contains(prompt(ordinary), "Reserve request_approval") || !strings.Contains(prompt(ordinary), "request_product_choice") {
		t.Fatal("ordinary Root project report lost existing decision guidance")
	}
	schemaCheck(t, newJobSchema(ordinary), `(.properties.actions.items.properties.type.enum | sort) == ["request_approval","request_product_choice"]`)
	t.Setenv("FAKE_RESULT", `{"text":"The PO accepted the fixture. The remaining project work stays open.","actions":[],"attachments":[]}`)
	got, err := runner.Execute(t.Context(), request)
	if err != nil || len(got.Actions) != 0 || got.Text == "" {
		t.Fatalf("milestone did not return plain text: %+v %v", got, err)
	}
	schema, err := os.ReadFile(filepath.Join(runner.dir(request.ID), "schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, string(schema), `.properties.actions.maxItems == 0 and
		.properties.attachments.maxItems == 0 and .properties.text.minLength == 1`)
	if _, state, err := runner.Recover(t.Context(), ordinary); err == nil || state != runtimeapi.Unknown {
		t.Fatalf("legacy Root report recovered as milestone: state=%s err=%v", state, err)
	}
	if got, state, err := runner.Recover(t.Context(), request); err != nil || state != runtimeapi.Completed || got.Text == "" {
		t.Fatalf("same milestone journal did not recover: state=%s err=%v", state, err)
	}
	if err := os.WriteFile(filepath.Join(runner.dir(request.ID), "schema.json"), []byte(newJobSchema(ordinary)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, state, err := runner.Recover(t.Context(), request); err == nil || state != runtimeapi.Unknown {
		t.Fatalf("marked milestone recovered through ordinary approval schema: state=%s err=%v", state, err)
	}
	approval := `{"text":"Fixture completed.","actions":[{"type":"request_approval","project":"fixture","title":"Additional scope","body":"Approve this separate action?","recipient":"","task":"","reply_to":"","depends_on":[]}],"attachments":[]}`
	if got, err := readContractRaw(t, request, approval); err == nil || len(got.Actions) != 0 {
		t.Fatalf("milestone accepted a vote action: %+v %v", got, err)
	}
	request.Kind = "operator_message"
	if err := validate(request); err == nil {
		t.Fatal("milestone capability accepted on ordinary operator request")
	}
}
