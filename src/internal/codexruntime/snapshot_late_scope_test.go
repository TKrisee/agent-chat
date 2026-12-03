package codexruntime

import (
	"context"
	"strings"
	"testing"
)

func TestNativeSavedSnapshotOverlapBindingMatchesOrdinaryPlan(t *testing.T) {
	const payload = `{"text":"","actions":[{"type":"queue_work_item","project":"alpha","title":"Later work","body":"Implement the scoped behavior.","recipient":"worker","plan_key":"implementation","external_issue_source":"tracker:fixture","external_issue_id":"INL-1234","external_issue_role":"implementation","saved_snapshot_id":"snapshot","saved_snapshot_revision":"r1","saved_snapshot_evidence":"implementation","saved_snapshot_identity":"1111111111111111111111111111111111111111111111111111111111111111"}],"attachments":[]}`
	for _, tc := range []struct {
		name, output       string
		isolated, accepted bool
	}{
		{"ordinary planning", payload, false, true},
		{"isolated planning", payload, true, false},
		{"missing revision", strings.Replace(payload, `"saved_snapshot_revision":"r1"`, `"saved_snapshot_revision":""`, 1), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, req, _ := setup(t)
			req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "assignment", "alpha", "parent"
			req.InitialProjectPlan, req.ReferenceSelection, req.IsolatedDirectAssignment = true, true, tc.isolated
			if !tc.isolated {
				schemaCheck(t, newJobSchema(req), `.properties.actions.items.properties | .saved_snapshot_id.type == "string" and .saved_snapshot_revision.type == "string"`)
			}
			t.Setenv("FAKE_RESULT", tc.output)
			result, err := r.Execute(context.Background(), req)
			if tc.accepted {
				if err != nil || len(result.Actions) != 1 || result.Actions[0].SavedSnapshotID != "snapshot" || result.Actions[0].SavedSnapshotRevision != "r1" {
					t.Fatalf("snapshot overlap decode: %+v %v", result.Actions, err)
				}
			} else if err == nil {
				t.Fatal("out-of-scope snapshot overlap was accepted")
			}
		})
	}
}

func TestNativeFulfillSnapshotScopeUsesTwoPinnedReportIDs(t *testing.T) {
	const payload = `{"text":"","actions":[{"type":"fulfill_snapshot_scope","project":"alpha","task":"old-child","title":"","body":"Both original criteria are met by these reports.","recipient":"","depends_on":["implementation-report","validation-report"],"saved_snapshot_id":"snapshot","saved_snapshot_revision":"r1","saved_snapshot_evidence":"","saved_snapshot_identity":"1111111111111111111111111111111111111111111111111111111111111111","saved_snapshot_criteria":"2222222222222222222222222222222222222222222222222222222222222222"}],"attachments":[]}`
	for _, tc := range []struct {
		name, output       string
		isolated, accepted bool
	}{
		{"ordinary follow-up", payload, false, true},
		{"foreign project", strings.Replace(payload, `"alpha"`, `"foreign"`, 1), false, false},
		{"missing validation", strings.Replace(payload, `,"validation-report"`, "", 1), false, false},
		{"isolated outcome", payload, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, req, _ := setup(t)
			req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "po_followup", "alpha", "parent"
			req.InitialProjectPlan, req.ParentPlanning, req.IndependentParentOutcome = true, true, tc.isolated
			t.Setenv("FAKE_RESULT", tc.output)
			result, err := r.Execute(context.Background(), req)
			if tc.accepted {
				if err != nil || len(result.Actions) != 1 || result.Actions[0].DependsOn[1] != "validation-report" {
					t.Fatalf("ordinary action: %#v %v", result.Actions, err)
				}
			} else if err == nil {
				t.Fatal("invalid fulfillment reached the service")
			}
		})
	}
}
