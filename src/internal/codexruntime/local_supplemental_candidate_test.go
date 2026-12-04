package codexruntime

import (
	"context"
	"errors"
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
	req.ActionOffersPinned = true
	req.ActionPlanKeys = req.LocalCandidateIssueKeys
	req.ActionReferenceIDs = []string{"a552eb9f-c530-4c51-b5ea-d66c34710a10"}
	req.Context = []runtimeapi.Message{
		{ID: "operator", Sender: "operator", Role: "operator"},
		{ID: "origin", Sender: "root", Role: "root"},
		{ID: "notice", Sender: "service", Role: "system"},
		{ID: "worker", Sender: "service", Role: "system", Text: "Registered Worker"},
	}
	schemaCheck(t, newJobSchema(req), `.properties.actions as $actions | $actions.maxItems==2 and ($actions.items.required | index("plan_key")!=null and index("reference_ids")!=null) and ($actions.items.properties|has("project")|not) and $actions.items.properties.plan_key.enum==["row-a","row-b"]`)
	if !strings.Contains(prompt(req), "plan_key") || strings.Contains(prompt(req), `set type=queue_work_item and project="fixture"`) {
		t.Fatal("the supplemental prompt did not use the exact catalog inputs")
	}
	const offered = `"type":"queue_work_item","recipient":"worker"`
	const raw = `{"text":"","actions":[{` + offered + `,"depends_on":[],"plan_key":"row-a","reference_ids":[]},{` + offered + `,"depends_on":["row-a"],"plan_key":"row-b","reference_ids":[]}],"attachments":[]}`
	got, err := readContractRaw(t, req, raw)
	if err != nil || len(got.Actions) != 2 || got.Actions[0].Project != req.ProjectID || got.Actions[1].PlanKey != "row-b" || len(got.Actions[1].DependsOn) != 1 {
		t.Fatalf("native discarded exact row selection or dependency: %+v %v", got, err)
	}
	for name, tc := range map[string]struct {
		raw  string
		want error
	}{
		"matching project":        {strings.Replace(raw, offered, offered+`,"project":"fixture"`, 1), nil},
		"empty project":           {strings.Replace(raw, offered, offered+`,"project":""`, 1), nil},
		"another project":         {strings.Replace(raw, offered, offered+`,"project":"other"`, 1), errActionContractProject},
		"foreign worker":          {strings.Replace(raw, offered, `"type":"queue_work_item","recipient":"unoffered"`, 1), errActionContractWorker},
		"both wrong":              {strings.Replace(raw, offered, `"type":"queue_work_item","recipient":"unoffered","project":"other"`, 1), errActionContractBinding},
		"malformed and unoffered": {strings.Replace(raw, offered, `"type":"queue_work_item","recipient":"unoffered","project":true`, 1), errActionContractShape},
		"expanded scope":          {strings.Replace(raw, offered, offered+`,"title":"new ungranted work"`, 1), errActionContractShape},
		"unknown row":             {strings.Replace(raw, `"plan_key":"row-b"`, `"plan_key":"row-c"`, 1), errActionContractShape},
		"unknown reference":       {strings.Replace(raw, `"reference_ids":[]`, `"reference_ids":["a552eb9f-c530-4c51-b5ea-d66c34710a11"]`, 1), errActionContractShape},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := readContractRaw(t, req, tc.raw)
			if !errors.Is(err, tc.want) || (err != nil && len(got.Actions) != 0) {
				t.Fatalf("contract result: %+v, %v, want %v", got, err, tc.want)
			}
		})
	}
	req.ActionOffersPinned = false
	req.ActionPlanKeys, req.ActionReferenceIDs = nil, nil
	inherited := `{"text":"","actions":[{"type":"queue_work_item","project":"","title":"","body":"","recipient":"worker","task":"","reply_to":"","depends_on":[],"plan_key":"row-a","reference_ids":[]}],"attachments":[]}`
	dir := r.dir(req.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"intent": fingerprint(req), "schema.json": legacyJobSchema(req), "result.json": inherited, "validation": "role_action_not_allowed",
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
