package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSupplementalCandidateSelectionSchema(t *testing.T) {
	r, req, _ := setup(t)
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
	schemaCheck(t, newJobSchema(req), `.properties.actions as $actions | $actions.maxItems==2 and ($actions.items.required | index("plan_key")!=null and index("reference_ids")!=null) and $actions.items.properties.reference_ids.minItems==0 and $actions.items.properties.project.enum==["fixture"]`)
	if !strings.Contains(prompt(req), `set type=queue_work_item and project="fixture"`) {
		t.Fatal("the supplemental prompt did not specify the exact project")
	}
	const raw = `{"text":"","actions":[{"type":"queue_work_item","project":"fixture","title":"","body":"","recipient":"worker","task":"","reply_to":"","depends_on":[],"plan_key":"row-a","reference_ids":[]},{"type":"queue_work_item","project":"fixture","title":"","body":"","recipient":"worker","task":"","reply_to":"","depends_on":["row-a"],"plan_key":"row-b","reference_ids":[]}],"attachments":[]}`
	got, err := readRaw(t, req, raw)
	if err != nil || len(got.Actions) != 2 || got.Actions[1].PlanKey != "row-b" || len(got.Actions[1].DependsOn) != 1 {
		t.Fatalf("native discarded exact row selection or dependency: %+v %v", got, err)
	}
	inherited := strings.ReplaceAll(raw, `"project":"fixture"`, `"project":""`)
	got, err = readRaw(t, req, inherited)
	if err != nil || len(got.Actions) != 2 || got.Actions[0].Project != req.ProjectID || got.Actions[1].Project != req.ProjectID {
		t.Fatalf("the batch did not inherit its pinned project: %+v %v", got, err)
	}
	for name, rejected := range map[string]string{
		"another project": strings.Replace(raw, `"project":"fixture"`, `"project":"other"`, 1),
		"expanded scope":  strings.Replace(raw, `"title":""`, `"title":"new ungranted work"`, 1),
	} {
		if _, err = readRaw(t, req, rejected); err == nil {
			t.Fatalf("native result accepted %s", name)
		}
	}
	dir := r.dir(req.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"intent": fingerprint(req), "result.json": inherited, "validation": "role_action_not_allowed",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	recovered, state, err := r.Recover(context.Background(), req)
	if err != nil || state != runtimeapi.Unknown || len(recovered.Actions) != 0 {
		t.Fatalf("a formerly rejected journal was treated as applied: %+v %s %v", recovered, state, err)
	}
}
