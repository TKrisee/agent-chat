package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestLocalCandidateEvidenceNativeSelection(t *testing.T) {
	_, req, _ := setup(t)
	req.Kind, req.Role, req.ProjectID, req.TaskID = "assignment", "po", "fixture", "task"
	req.IsolatedDirectAssignment, req.IsolatedOperatorIntake = true, true
	req.Context = []runtimeapi.Message{
		{ID: "operator", Sender: "operator", Role: "operator", Text: "Current local candidate request"},
		{ID: "brief", Sender: "service", Role: "system", Text: "Scoped brief"},
		{ID: "denial", Sender: "operator", Role: "operator", Text: "Separate denial"},
		{ID: "worker", Sender: "service", Role: "system", Text: "Registered Worker"},
	}
	ordinary := req
	req.LocalCandidateReportIDs = []string{"11111111-1111-4111-8111-111111111111"}
	const file = "22222222-2222-4222-8222-222222222222"
	const raw = `{"text":"","actions":[{"type":"queue_work_item","project":"fixture","title":"","body":"","recipient":"worker","task":"","reply_to":"","depends_on":[],"reference_ids":["` + file + `"]}],"attachments":[]}`
	schemaCheck(t, newJobSchema(req), `.properties.actions.items as $a | ($a.required | index("reference_ids") != null) and $a.properties.reference_ids.minItems == 1`)
	out, err := readRaw(t, req, raw)
	if err != nil || len(out.Actions) != 1 || len(out.Actions[0].ReferenceIDs) != 1 || out.Actions[0].ReferenceIDs[0] != file {
		t.Fatalf("candidate reference was not returned to the service: %+v %v", out, err)
	}
	for name, modify := range map[string]string{
		"missing refs":  strings.Replace(raw, `["`+file+`"]`, "[]", 1),
		"changed brief": strings.Replace(raw, `"body":""`, `"body":"Altered scope"`, 1),
	} {
		if _, err := readRaw(t, req, modify); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
	if _, err := readRaw(t, ordinary, raw); err == nil || fingerprint(ordinary) == fingerprint(req) {
		t.Fatal("ordinary intake should reject candidate references and not share its journal")
	}
}
