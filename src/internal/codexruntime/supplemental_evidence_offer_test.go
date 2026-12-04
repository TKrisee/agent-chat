package codexruntime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSupplementalEvidenceShareRequiresOfferedRowKey(t *testing.T) {
	r, req, _ := setup(t)
	req.Role, req.Kind, req.ProjectID = "worker", "operator_message", "alpha"
	const key = "07000000-0000-4000-8000-000000000001"
	req.SupplementalEvidenceOffers = []runtimeapi.SupplementalEvidenceOffer{{Key: key, Issue: "SCOPED-1"}}
	assertSchema := exec.Command(r.cfg.JQPath, "-e", "--arg", "key", key,
		`.properties.actions.items.properties.plan_key.enum == ["",$key]`)
	assertSchema.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := assertSchema.CombinedOutput(); err != nil {
		t.Fatalf("schema: %v %s", err, out)
	}
	for _, testKey := range []string{"", key, "07000000-0000-4000-8000-000000000009"} {
		dir := t.TempDir()
		raw := fmt.Sprintf(`{"text":"The comparison is complete.","attachments":[],"actions":[{"type":"share_with_po","project":"","title":"","body":"The existing seam can be checked locally.","recipient":"","reply_to":"","depends_on":[],"plan_key":%q}]}`, testKey)
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		result, err := r.readResult(context.Background(), dir, req)
		if testKey != "" && testKey != key {
			if err == nil {
				t.Fatal("unoffered row was accepted")
			}
		} else if err != nil || len(result.Actions) != 1 || result.Actions[0].PlanKey != testKey {
			t.Fatalf("valid evidence share was rejected: %+v %v", result, err)
		}
	}
}

func TestSupplementalReofferNativeResultUsesOnlyFrozenRow(t *testing.T) {
	const key = "07000000-0000-4000-8000-000000000001"
	req := runtimeapi.Request{
		Role: "po", Kind: "assignment", AgentID: "owner", TaskID: "parent", ProjectID: "fixture",
		IsolatedOperatorIntake: true, IsolatedDirectAssignment: true, LocalCandidateIssueKeys: []string{key},
		ActionOffersPinned: true, ActionPlanKeys: []string{key},
		Context: []runtimeapi.Message{{ID: "root"}, {ID: "operator"}, {ID: "evidence"}, {ID: "worker", Sender: "service", Role: "system"}},
	}
	schemaCheck(t, newJobSchema(req), `.properties.actions | .maxItems == 1 and
		(.items.properties | keys) == ["depends_on","plan_key","recipient","type"]`)
	raw := fmt.Sprintf(`{"text":"The blocker is resolved.","actions":[{"type":"queue_work_item","recipient":"worker","plan_key":%q,"depends_on":[]}],"attachments":[]}`, key)
	got, err := readContractRaw(t, req, raw)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].Project != req.ProjectID || got.Actions[0].PlanKey != key {
		t.Fatalf("fresh native reoffer did not retain the approved context: %+v %v", got, err)
	}
	withDependency := strings.Replace(raw, `"depends_on":[]`, fmt.Sprintf(`"depends_on":[%q]`, key), 1)
	if got, err = readContractRaw(t, req, withDependency); err == nil || len(got.Actions) != 0 {
		t.Fatalf("one-row reoffer accepted a competing prerequisite: %+v %v", got, err)
	}
}
