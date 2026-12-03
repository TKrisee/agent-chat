package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSupplementalCandidateSelectionSchema(t *testing.T) {
	_, req, _ := setup(t)
	req.Kind, req.Role, req.ProjectID, req.TaskID = "assignment", "po", "fixture", "task"
	req.IsolatedDirectAssignment, req.IsolatedOperatorIntake = true, true
	req.LocalCandidateIssueKeys = []string{"row-a", "row-b"}
	req.LocalCandidateReportIDs = []string{"11111111-1111-4111-8111-111111111111"}
	req.Context = []runtimeapi.Message{
		{ID: "operator", Sender: "operator", Role: "operator"},
		{ID: "origin", Sender: "root", Role: "root"},
		{ID: "notice", Sender: "service", Role: "system"},
		{ID: "worker", Sender: "service", Role: "system", Text: "Registered Worker"},
	}
	schemaCheck(t, newJobSchema(req), `.properties.actions as $actions | $actions.maxItems==2 and ($actions.items.required | index("plan_key")!=null and index("reference_ids")!=null) and $actions.items.properties.reference_ids.minItems==0`)
	const raw = `{"text":"","actions":[{"type":"queue_work_item","project":"fixture","title":"","body":"","recipient":"worker","task":"","reply_to":"","depends_on":[],"plan_key":"row-a","reference_ids":[]},{"type":"queue_work_item","project":"fixture","title":"","body":"","recipient":"worker","task":"","reply_to":"","depends_on":["row-a"],"plan_key":"row-b","reference_ids":[]}],"attachments":[]}`
	got, err := readRaw(t, req, raw)
	if err != nil || len(got.Actions) != 2 || got.Actions[1].PlanKey != "row-b" || len(got.Actions[1].DependsOn) != 1 {
		t.Fatalf("native discarded exact row selection or dependency: %+v %v", got, err)
	}
	if _, err = readRaw(t, req, strings.Replace(raw, `"title":""`, `"title":"new ungranted work"`, 1)); err == nil {
		t.Fatal("native result expanded an authorized row")
	}
}
