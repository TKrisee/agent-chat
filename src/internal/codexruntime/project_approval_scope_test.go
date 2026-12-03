package codexruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestNativeProjectApprovalRequiresOfferedSubject(t *testing.T) {
	const offered = "3b911d67-a25e-4e8a-bacf-58a262fe3f22"
	const other = "a5808860-02b3-4f4a-9b51-ec798ed37ed5"
	work := t.TempDir()
	req := runtimeapi.Request{Role: "po", ProjectID: "alpha", TaskID: "parent", Kind: "po_followup",
		Workspace: work, ParentPlanning: true, InitialProjectPlan: true, ReferenceSelection: true,
		ProjectApprovalSubjects: []string{offered}}
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	file := filepath.Join(work, "result.json")
	for _, id := range []string{offered, other} {
		body := fmt.Sprintf(`{"text":"","actions":[{"type":"request_approval","project":"alpha","title":"Product decision","body":"Should this behavior change?","recipient":"operator","task":"","reply_to":"","depends_on":[%q]}],"attachments":[]}`, id)
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		result, err := r.readResult(context.Background(), work, req)
		if id == offered {
			if err != nil || len(result.Actions) != 1 || !slices.Equal(result.Actions[0].DependsOn, []string{id}) {
				t.Fatalf("offered subject lost: %+v, %v", result.Actions, err)
			}
		} else if !errors.Is(err, errRoleAction) {
			t.Fatalf("unoffered subject accepted: %v", err)
		}
	}
}

func TestNativeQualifiedProjectApprovalAssessmentIsBounded(t *testing.T) {
	work := t.TempDir()
	req := runtimeapi.Request{Role: "po", ProjectID: "alpha", TaskID: "parent", Kind: "approval_approved",
		Workspace: work, ProjectApprovalAnswer: true}
	if !schemaActionOffered(req, runtimeapi.ProjectApprovalAssessmentAction) || schemaActionOffered(req, "queue_work_item") {
		t.Fatal("qualified approval assessment exposes ordinary dispatch")
	}
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	file := filepath.Join(work, "result.json")
	for _, disposition := range []string{"needs_revision", "A replacement brief for this child."} {
		body := fmt.Sprintf(`{"text":"","actions":[{"type":"assess_project_approval","project":"alpha","title":"","body":%q,"recipient":"","task":"child","reply_to":"","depends_on":[]}],"attachments":[]}`, disposition)
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		result, err := r.readResult(context.Background(), work, req)
		if disposition == "needs_revision" {
			if err != nil || len(result.Actions) != 1 || result.Actions[0].Body != disposition {
				t.Fatalf("valid bounded assessment lost: %+v, %v", result.Actions, err)
			}
		} else if !errors.Is(err, errRoleAction) {
			t.Fatalf("rewrite accepted in assessment: %v", err)
		}
	}
}
