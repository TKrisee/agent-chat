package codexruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

// flatRow fills every field the strict PO planning schema requires, as the
// native model must, and applies overrides.
func flatRow(kind string, overrides map[string]any) map[string]any {
	row := map[string]any{"type": kind, "project": "alpha", "title": "", "body": "", "recipient": "", "task": "", "reply_to": "",
		"depends_on": []string{}, "reuse_workspace_job": "", "reference_ids": []string{}, "model": "", "category": "", "model_reason": "",
		"provider": "", "effort": "", "external_issue_source": "", "external_issue_id": "", "external_issue_role": "", "plan_key": "",
		"plan_blocked_reason": "", "clean_workspace": false}
	for k, v := range overrides {
		row[k] = v
	}
	return row
}

func planningAssignment(dir string) runtimeapi.Request {
	return runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: "parent", Workspace: dir, ModelSelection: true,
		ReferenceSelection: true, InitialProjectPlan: true, ArtifactRecovery: true, CleanWorkspaceSelection: true}
}

// Reproduces an ordinary direct-assignment plan whose progress note also
// carried tracker or category metadata. Strict mode requires those
// fields on every row and report_progress never reads them; the whole result
// used to fail validation and the job became uncertain.
func TestStrayPlanningMetadataOnUnrelatedRowsKeepsTheResult(t *testing.T) {
	dir := t.TempDir()
	req := planningAssignment(dir)
	var work []map[string]any
	for i := range 3 {
		work = append(work, flatRow("queue_work_item", map[string]any{"title": fmt.Sprintf("Step %d", i), "body": "Do the scoped step.",
			"recipient": "Analyst", "category": "implementation", "model_reason": "bounded edit", "plan_key": fmt.Sprintf("step-%d", i),
			"external_issue_source": "linear", "external_issue_id": fmt.Sprintf("ENG-%d", 100+i), "external_issue_role": "implementation"}))
	}
	stray := map[string]map[string]any{
		"tracker":         {"external_issue_source": "linear", "external_issue_id": "ENG-100", "external_issue_role": "planning"},
		"partial tracker": {"external_issue_id": "ENG-100"},
		"category":        {"category": "reasoning", "model_reason": "planning summary"},
	}
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for name, fields := range stray {
		for _, extra := range []map[string]any{
			flatRow("report_progress", map[string]any{"body": "Planned three tracked steps."}),
			flatRow("post_group", map[string]any{"body": "Planning is underway."}),
			flatRow("create_worker", map[string]any{"title": "Analyst"}),
		} {
			t.Run(name+" on "+extra["type"].(string), func(t *testing.T) {
				for k, v := range fields {
					extra[k] = v
				}
				writeRoutingResult(t, dir, append(append([]map[string]any{}, work...), extra))
				result, err := runner.readResult(context.Background(), dir, req)
				if err != nil || len(result.Actions) != 4 {
					t.Fatalf("result rejected beside valid rows: %v actions=%d", err, len(result.Actions))
				}
				a := result.Actions[3]
				if a.Type != extra["type"] || a.ExternalIssueSource != "" || a.ExternalIssueID != "" || a.ExternalIssueRole != "" || a.Category != "" || a.ModelReason != "" {
					t.Fatalf("stray metadata reached the service: %+v", a)
				}
				for _, q := range result.Actions[:3] {
					if q.ExternalIssueID == "" || q.PlanKey == "" || q.Category != "implementation" || q.ModelReason != "bounded edit" {
						t.Fatalf("work row metadata lost: %+v", q)
					}
				}
			})
		}
	}
	// Ordinary review offers category; a receipt row may carry a stray copy.
	review := runtimeapi.Request{Role: "po", Kind: "review", ProjectID: "alpha", TaskID: "child", Workspace: dir, ModelSelection: true}
	receipt := []map[string]any{flatRow("accept_result", map[string]any{"category": "routine_checks"}), flatRow("report", map[string]any{"body": "Reviewed."})}
	for _, row := range receipt {
		// Review does not offer clean_workspace or the plan fields.
		for _, field := range []string{"clean_workspace", "reference_ids", "plan_key", "plan_blocked_reason", "external_issue_source", "external_issue_id", "external_issue_role"} {
			delete(row, field)
		}
	}
	writeRoutingResult(t, dir, receipt)
	if result, err := runner.readResult(context.Background(), dir, review); err != nil || len(result.Actions) != 2 || result.Actions[0].Category != "" {
		t.Fatalf("review receipt with stray category: %v %+v", err, result.Actions)
	}
}

// Fields that select a model, provider, workspace, references, prerequisites,
// a predecessor or a replan, and the plan_key and plan_blocked_reason fields
// that choose the plan path, stay fail-closed on rows that do not own them; a
// turn that does not offer a metadata field still rejects it.
func TestStrayAuthorityFieldsAndUnofferedMetadataStayStrict(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	plan := planningAssignment(dir)
	plan.ReplanPlanRows = []runtimeapi.ReplanPlanRow{{}}
	work := flatRow("queue_work_item", map[string]any{"title": "Step", "body": "Do it.", "recipient": "Analyst", "plan_key": "step-0"})
	authority := map[string]map[string]any{
		"depends_on":          {"depends_on": []string{"step-0"}},
		"reference_ids":       {"reference_ids": []string{"0f8fad5b-d9cb-469f-a165-70867728950e"}},
		"reuse_workspace_job": {"reuse_workspace_job": "job-1"},
		"clean_workspace":     {"clean_workspace": true},
		"plan_predecessor":    {"plan_predecessor": "row-1"},
		"replan_from_task":    {"replan_from_task": "task-1"},
		"model":               {"model": "gpt-astra"},
		"provider":            {"provider": "local:x"},
		"effort":              {"effort": "high"},
		"plan_key":            {"plan_key": "step-1"},
		"plan_blocked_reason": {"plan_blocked_reason": "waiting for review"},
	}
	for name, fields := range authority {
		for _, kind := range []string{"report_progress", "post_group", "create_worker"} {
			if kind == "create_worker" && (name == "model" || name == "provider" || name == "effort") {
				continue
			}
			t.Run(name+" on "+kind, func(t *testing.T) {
				row := flatRow(kind, map[string]any{"body": "Note."})
				if kind == "create_worker" {
					row = flatRow(kind, map[string]any{"title": "Analyst"})
				}
				for k, v := range fields {
					row[k] = v
				}
				writeRoutingResult(t, dir, []map[string]any{work, row})
				if _, err := runner.readResult(context.Background(), dir, plan); !errors.Is(err, errRoleAction) {
					t.Fatalf("authority field %s on %s was not fail-closed: %v", name, kind, err)
				}
			})
		}
	}
	for name, tc := range map[string]struct {
		req runtimeapi.Request
		row map[string]any
	}{
		"worker":              {runtimeapi.Request{Role: "worker", Kind: "work", ProjectID: "alpha", TaskID: "c", Workspace: dir}, map[string]any{"type": "post_group", "project": "alpha", "title": "", "body": "Note.", "recipient": "", "category": "reasoning", "plan_key": "x"}},
		"fast handoff":        {runtimeapi.Request{Role: "po", Kind: "po_continue", ProjectID: "alpha", TaskID: "parent", Workspace: dir, FastHandoff: true, ModelSelection: true}, flatRow("queue_work_item", map[string]any{"title": "T", "body": "B", "recipient": "Analyst", "plan_key": "x"})},
		"no model selection":  {runtimeapi.Request{Role: "po", Kind: "review", ProjectID: "alpha", TaskID: "child", Workspace: dir}, flatRow("report", map[string]any{"body": "Reviewed.", "category": "reasoning"})},
		"review without plan": {runtimeapi.Request{Role: "po", Kind: "review", ProjectID: "alpha", TaskID: "child", Workspace: dir, ModelSelection: true}, flatRow("report", map[string]any{"body": "Reviewed.", "plan_key": "x"})},
		"root":                {runtimeapi.Request{Role: "root", Kind: "operator_message", Workspace: dir}, flatRow("delegate", map[string]any{"title": "T", "body": "B", "plan_key": "x"})},
		"request_artifact":    {withoutArtifactRecovery(planningAssignment(dir)), flatRow("request_artifact", map[string]any{"body": "Need it.", "reply_to": "m", "plan_key": "step-0", "external_issue_id": "ENG-1"})},
	} {
		t.Run("unoffered "+name, func(t *testing.T) {
			writeRoutingResult(t, dir, []map[string]any{tc.row})
			if _, err := runner.readResult(context.Background(), dir, tc.req); err == nil {
				t.Fatalf("%s accepted metadata outside its offer", name)
			}
		})
	}
}

// A plan_key, plan_blocked_reason or tracker identity is the only plan
// metadata in the result and sits on a row that does not own it, beside
// unkeyed work rows. Clearing it would move those rows onto the direct path,
// where depends_on resolves against child titles, so the result stays
// rejected as at 43425ec.
func TestSoleStrayPlanMetadataBesideUnkeyedWorkIsRejected(t *testing.T) {
	dir := t.TempDir()
	req := planningAssignment(dir)
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for name, fields := range map[string]map[string]any{
		"plan_key":            {"plan_key": "step-0"},
		"plan_blocked_reason": {"plan_blocked_reason": "waiting for review"},
		"tracker":             {"external_issue_source": "linear", "external_issue_id": "ENG-100", "external_issue_role": "planning"},
	} {
		for _, kind := range []string{"report_progress", "post_group"} {
			t.Run(name+" on "+kind, func(t *testing.T) {
				rows := []map[string]any{
					flatRow("queue_work_item", map[string]any{"title": "Survey", "body": "Survey the evidence.", "recipient": "Analyst"}),
					flatRow("queue_work_item", map[string]any{"title": "Verify", "body": "Verify the survey.", "recipient": "Analyst", "depends_on": []string{"Survey"}}),
				}
				stray := flatRow(kind, map[string]any{"body": "Planned two steps."})
				for k, v := range fields {
					stray[k] = v
				}
				writeRoutingResult(t, dir, append(rows, stray))
				if _, err := runner.readResult(context.Background(), dir, req); !errors.Is(err, errRoleAction) {
					t.Fatalf("sole stray %s on %s changed the result path: %v", name, kind, err)
				}
			})
		}
	}
}

// The schema offers each metadata field exactly when the decoder may clear a
// stray copy. The isolated and independent modes decode before that step and
// keep the typed fields for their own per-row service rejection.
func TestFlatMetadataSchemaAndDecoderShareOnePredicate(t *testing.T) {
	modes := map[string]runtimeapi.Request{
		"assignment plan":    planningAssignment(""),
		"assignment no plan": {Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: "parent", ModelSelection: true, ReferenceSelection: true},
		"parent planning":    {Role: "po", Kind: "po_followup", ProjectID: "alpha", TaskID: "parent", ModelSelection: true, ReferenceSelection: true, InitialProjectPlan: true, ParentPlanning: true},
		"review":             {Role: "po", Kind: "review", ProjectID: "alpha", TaskID: "child", ModelSelection: true},
		"child hold review":  {Role: "po", Kind: "review", ProjectID: "alpha", TaskID: "child", ModelSelection: true, ChildHoldReview: true},
		"fast handoff":       {Role: "po", Kind: "po_continue", ProjectID: "alpha", TaskID: "parent", ModelSelection: true, FastHandoff: true},
		"isolated direct":    {Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: "parent", IsolatedDirectAssignment: true, InitialProjectPlan: true, IsolatedReadyActions: []runtimeapi.Action{{Type: "queue_work_item", PlanKey: "ready"}}},
		"independent review": {Role: "po", Kind: "review", ProjectID: "alpha", TaskID: "child", IndependentReviewIsolation: true},
		"root":               {Role: "root", Kind: "operator_message"},
		"worker":             {Role: "worker", Kind: "work", ProjectID: "alpha", TaskID: "c"},
	}
	for name, req := range modes {
		schema := newJobSchema(req)
		for field := range flatMetadataReaders {
			if offered := strings.Contains(schema, `"`+field+`":{`); offered != flatMetadataOffered(req, field) {
				t.Errorf("%s: %s schema=%v predicate=%v", name, field, offered, !offered)
			}
		}
	}
	dir := t.TempDir()
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	for name, req := range map[string]runtimeapi.Request{
		"isolated direct":     {Role: "po", Kind: "assignment", ProjectID: "alpha", TaskID: "parent", Workspace: dir, IsolatedDirectAssignment: true, InitialProjectPlan: true},
		"independent outcome": {Role: "po", Kind: "po_followup", ProjectID: "alpha", TaskID: "parent", Workspace: dir, IndependentParentOutcome: true},
	} {
		writeRoutingResult(t, dir, []map[string]any{flatRow("report_progress", map[string]any{"body": "Note.", "external_issue_source": "linear", "external_issue_id": "ENG-1", "external_issue_role": "planning"})})
		result, err := runner.readResult(context.Background(), dir, req)
		if err != nil || len(result.Actions) != 1 || result.Actions[0].ExternalIssueID != "ENG-1" {
			t.Fatalf("%s changed its per-row decoding: %v %+v", name, err, result.Actions)
		}
	}
}

// withoutArtifactRecovery withholds request_artifact, so none of its fields are
// offered. With recovery offered, the decoder clears the work-row fields a
// request_artifact never reads; see TestArtifactRequestIgnoresUnusedWorkRowFields.
func withoutArtifactRecovery(req runtimeapi.Request) runtimeapi.Request {
	req.ArtifactRecovery = false
	return req
}
