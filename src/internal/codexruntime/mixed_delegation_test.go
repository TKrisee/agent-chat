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

func TestMixedPODelegationBindsOnlyQueueAction(t *testing.T) {
	req := runtimeapi.Request{Role: "po", AgentID: "owner", Kind: "assignment", ProjectID: "fixture", TaskID: "parent", ReferenceSelection: true}
	const queue = `{"type":"queue_work_item","project":"","title":"Fixture result","body":"Produce a small local result.","recipient":"Worker created in this turn","depends_on":[]}`
	const progress = `{"type":"report_progress","project":"","title":"","body":"Progress on separate work.","recipient":"root","depends_on":[]}`
	raw := `{"text":"","actions":[` + queue + `,` + progress + `],"attachments":[]}`
	schemaCheck(t, newJobSchema(req), `(.description | contains("For queue_work_item")) and (.properties.actions.items.properties.type.enum | contains(["queue_work_item","create_one_shot_worker","report_progress"]))`)
	if !strings.Contains(prompt(req), "leave project empty to use the current project") {
		t.Fatal("prompt missing shared queue contract")
	}
	for name, payload := range map[string]string{
		"empty":    raw,
		"omitted":  strings.Replace(raw, `"project":"",`, "", 1),
		"matching": strings.Replace(raw, `"project":""`, `"project":"fixture"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			result, err := readContractRaw(t, req, payload)
			if err != nil || len(result.Actions) != 2 || result.Actions[0].Project != req.ProjectID ||
				result.Actions[0].Recipient != "Worker created in this turn" || result.Actions[1].Project != "" {
				t.Fatalf("mixed delegation changed unbound fields or sibling action: %+v %v", result, err)
			}
		})
	}
	wrong := strings.Replace(raw, `"project":""`, `"project":"foreign"`, 1)
	if result, err := readContractRaw(t, req, wrong); !errors.Is(err, errActionContractBinding) || len(result.Actions) != 0 {
		t.Fatalf("foreign project was not rejected atomically: %+v %v", result, err)
	}

	dir := t.TempDir()
	for name, contents := range map[string]string{"schema.json": legacyJobSchema(req), "result.json": raw} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runner := Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	previous, err := runner.readResult(context.Background(), dir, req)
	if err != nil || len(previous.Actions) != 2 || previous.Actions[0].Project != "" {
		t.Fatalf("historical projection changed: %+v %v", previous, err)
	}
}

func TestMixedPODelegationPinsOnlyExplicitAttachmentOffers(t *testing.T) {
	req := runtimeapi.Request{Role: "po", AgentID: "owner", Kind: "po_followup", ProjectID: "fixture", TaskID: "parent", ReferenceSelection: true}
	const original = "aaaaaaaa-1111-4111-8111-111111111111"
	const other = "bbbbbbbb-2222-4222-8222-222222222222"
	payload := `{"text":"","actions":[{"type":"queue_work_item","project":"","title":"Fixture result","body":"Use an eligible reference.","recipient":"Worker","depends_on":[],"reference_ids":["` + original + `"]}],"attachments":[]}`
	if got, err := readContractRaw(t, req, payload); err != nil || len(got.Actions) != 1 {
		t.Fatalf("unpinned ordinary turn excluded durable service selection: %+v %v", got, err)
	}
	req.ActionOffersPinned = true
	if got, err := readContractRaw(t, req, payload); !errors.Is(err, errActionContractBinding) || len(got.Actions) != 0 {
		t.Fatalf("empty pinned selection accepted a reference: %+v %v", got, err)
	}
	req.ActionReferenceIDs = []string{original}
	if got, err := readContractRaw(t, req, payload); err != nil || len(got.Actions) != 1 {
		t.Fatalf("offered reference rejected: %+v %v", got, err)
	}
	if got, err := readContractRaw(t, req, strings.Replace(payload, original, other, 1)); !errors.Is(err, errActionContractBinding) || len(got.Actions) != 0 {
		t.Fatalf("unoffered reference returned: %+v %v", got, err)
	}
}

func TestMixedRootDelegationLeavesProjectChoiceAndRecipientCompatibility(t *testing.T) {
	req := runtimeapi.Request{Role: "root", AgentID: "root", Kind: "operator_message"}
	schemaCheck(t, newJobSchema(req), `(.description | contains("current appointed project owner")) and (.properties.actions.items.properties.type.enum | contains(["create_project","delegate","request_approval"]))`)
	for _, recipient := range []string{"", "already-pinned-po"} {
		raw := `{"text":"","actions":[{"type":"delegate","project":"chosen-project","title":"Fixture","body":"Investigate a local fixture.","recipient":"` + recipient + `"}],"attachments":[]}`
		got, err := readContractRaw(t, req, raw)
		if err != nil || len(got.Actions) != 1 || got.Actions[0].Recipient != recipient || got.Actions[0].Project != "chosen-project" {
			t.Fatalf("Root delegate changed service-owned routing input: %+v %v", got, err)
		}
	}
}

func TestDirectRootParentAssignmentOffersOnlySupportedDelegation(t *testing.T) {
	po := runtimeapi.Request{Role: "po", AgentID: "owner", Kind: "assignment", ProjectID: "fixture", TaskID: "parent"}
	scoped := po
	scoped.DirectRootParentAssignment = true
	schemaCheck(t, newJobSchema(scoped), `.properties.actions.items.properties.type.enum as $actions |
		($actions | contains(["queue_work_item","create_worker","report_progress"])) and
		($actions | index("queue_worker") == null and index("accept_result") == null)`)
	schemaCheck(t, newJobSchema(po), `.properties.actions.items.properties.type.enum | contains(["queue_worker","queue_work_item"])`)
	review := po
	review.Kind = "review"
	schemaCheck(t, newJobSchema(review), `.properties.actions.items.properties.type.enum | contains(["accept_result","report"])`)
	for _, action := range []string{"queue_worker", "accept_result"} {
		raw := `{"text":"","actions":[{"type":"` + action + `","project":"fixture","title":"","body":"","recipient":""}],"attachments":[]}`
		if got, err := readContractRaw(t, scoped, raw); !errors.Is(err, errRoleAction) || len(got.Actions) != 0 {
			t.Fatalf("direct Root parent admitted %s: %+v %v", action, got, err)
		}
	}
	raw := `{"text":"","actions":[{"type":"queue_work_item","title":"Fixture","body":"Complete the fixture.","recipient":"worker"}],"attachments":[]}`
	if got, err := readContractRaw(t, scoped, raw); err != nil || len(got.Actions) != 1 || got.Actions[0].Project != po.ProjectID {
		t.Fatalf("direct Root parent rejected scoped work item: %+v %v", got, err)
	}
}
