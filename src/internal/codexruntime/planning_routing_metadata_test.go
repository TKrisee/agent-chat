package codexruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func writeRoutingResult(t *testing.T, dir string, actions []map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"text": "", "actions": actions, "attachments": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "result.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

// Reproduces the parent planning follow-up whose required model field was
// filled on work items: every row used to be discarded as an unauthorized
// action and the turn became uncertain.
func TestParentPlanningFollowupKeepsWorkItemRoutingForScopedRejection(t *testing.T) {
	dir := t.TempDir()
	req := runtimeapi.Request{Role: "po", Kind: "po_followup", ProjectID: "alpha", TaskID: "parent", Workspace: dir,
		ModelSelection: true, ParentPlanning: true, ReferenceSelection: true, InitialProjectPlan: true}
	var schema struct {
		Properties struct {
			Actions struct {
				Items struct {
					Required   []string `json:"required"`
					Properties struct {
						Type struct {
							Enum []string `json:"enum"`
						} `json:"type"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"actions"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(newJobSchema(req)), &schema); err != nil {
		t.Fatal(err)
	}
	items := schema.Properties.Actions.Items
	if !slices.Contains(items.Required, "model") || !slices.Contains(items.Properties.Type.Enum, "queue_work_item") || !slices.Contains(items.Properties.Type.Enum, "report_progress") {
		t.Fatalf("incident schema changed: required=%v enum=%v", items.Required, items.Properties.Type.Enum)
	}
	var actions []map[string]any
	for i := range 36 {
		row := map[string]any{"type": "queue_work_item", "project": "alpha", "title": fmt.Sprintf("Step %02d", i), "body": "Produce the scoped evidence.",
			"recipient": "Reviewer", "task": "", "reply_to": "", "depends_on": []string{}, "reuse_workspace_job": "", "reference_ids": []string{},
			"model": "", "category": "implementation", "model_reason": "", "provider": "", "effort": "",
			"external_issue_source": "", "external_issue_id": "", "external_issue_role": "", "plan_key": fmt.Sprintf("step-%02d", i), "plan_blocked_reason": ""}
		if i%6 == 0 {
			row["model"] = "gpt-astra"
		}
		if i == 7 {
			row["effort"] = "high"
		}
		actions = append(actions, row)
	}
	actions = append(actions, map[string]any{"type": "report_progress", "project": "alpha", "title": "", "body": "Planned the next round.", "recipient": ""})
	writeRoutingResult(t, dir, actions)
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	result, err := runner.readResult(context.Background(), dir, req)
	if err != nil || len(result.Actions) != 37 {
		t.Fatalf("parent planning result: %v actions=%d", err, len(result.Actions))
	}
	routed := 0
	for _, a := range result.Actions[:36] {
		if a.Type != "queue_work_item" || a.Category != "implementation" || a.PlanKey == "" {
			t.Fatalf("work item not preserved: %+v", a)
		}
		if a.Model != "" || a.Effort != "" {
			routed++
		}
	}
	if routed != 7 || result.Actions[0].Model != "gpt-astra" || result.Actions[7].Effort != "high" || result.Actions[36].Type != "report_progress" {
		t.Fatalf("routing fields were not preserved for service rejection: routed=%d", routed)
	}
	// Receipt and progress actions still cannot carry worker routing.
	actions[36]["model"] = "gpt-astra"
	writeRoutingResult(t, dir, actions)
	if _, err := runner.readResult(context.Background(), dir, req); !errors.Is(err, errRoleAction) {
		t.Fatalf("progress accepted worker routing: %v", err)
	}
}

// Wherever the strict schema offers model, provider and effort on a planning
// action, the decoder must admit them there; the service decides the row.
func TestWorkerRoutingSchemaAndDecoderAgreeForPOModes(t *testing.T) {
	base := runtimeapi.Request{Role: "po", ProjectID: "alpha", TaskID: "parent", ModelSelection: true}
	modes := map[string]func(*runtimeapi.Request){
		"assignment": func(r *runtimeapi.Request) { r.Kind = "assignment" },
		"assignment plan": func(r *runtimeapi.Request) {
			r.Kind, r.ReferenceSelection, r.InitialProjectPlan = "assignment", true, true
		},
		"continue":        func(r *runtimeapi.Request) { r.Kind = "po_continue" },
		"fast handoff":    func(r *runtimeapi.Request) { r.Kind, r.FastHandoff = "po_continue", true },
		"followup":        func(r *runtimeapi.Request) { r.Kind = "po_followup" },
		"parent planning": func(r *runtimeapi.Request) { r.Kind, r.ParentPlanning = "po_followup", true },
		"parent planning plan": func(r *runtimeapi.Request) {
			r.Kind, r.ParentPlanning, r.ReferenceSelection, r.InitialProjectPlan = "po_followup", true, true, true
		},
		"coordinated planning":       func(r *runtimeapi.Request) { r.Kind, r.ParentPlanning, r.POCoordination = "po_followup", true, true },
		"ordinary review":            func(r *runtimeapi.Request) { r.Kind, r.TaskID = "review", "child" },
		"approval approved":          func(r *runtimeapi.Request) { r.Kind = "approval_approved" },
		"child receipt only":         func(r *runtimeapi.Request) { r.Kind, r.ChildReceiptOnly = "po_followup", true },
		"child hold review":          func(r *runtimeapi.Request) { r.Kind, r.ChildHoldReview = "review", true },
		"report only":                func(r *runtimeapi.Request) { r.Kind, r.ReportOnly = "po_followup", true },
		"parent hold progress":       func(r *runtimeapi.Request) { r.Kind, r.ParentHoldProgressReview = "po_followup", true },
		"model selection off":        func(r *runtimeapi.Request) { r.Kind, r.ModelSelection = "po_followup", false },
		"parent planning, selection": func(r *runtimeapi.Request) { r.Kind, r.ParentPlanning, r.ModelSelection = "po_followup", true, false },
	}
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	checked := 0
	for name, mutate := range modes {
		t.Run(name, func(t *testing.T) {
			req := base
			mutate(&req)
			dir := t.TempDir()
			req.Workspace = dir
			var schema struct {
				Properties struct {
					Actions struct {
						Items struct {
							Required   []string `json:"required"`
							Properties struct {
								Model *struct{} `json:"model"`
								Type  struct {
									Enum []string `json:"enum"`
								} `json:"type"`
							} `json:"properties"`
						} `json:"items"`
					} `json:"actions"`
				} `json:"properties"`
			}
			if err := json.Unmarshal([]byte(newJobSchema(req)), &schema); err != nil {
				t.Fatal(err)
			}
			items := schema.Properties.Actions.Items
			offered := items.Properties.Model != nil
			if offered != slices.Contains(items.Required, "model") || offered != slices.Contains(items.Required, "provider") || offered != slices.Contains(items.Required, "effort") {
				t.Fatalf("routing fields offered=%v but required=%v", offered, items.Required)
			}
			for _, action := range []string{"create_worker", "create_one_shot_worker", "queue_work_item"} {
				row := map[string]any{"type": action, "project": "alpha", "title": "Analyst", "body": "Inspect the evidence.", "recipient": "", "model": "gpt-astra", "provider": "", "effort": "high"}
				if action == "queue_work_item" {
					row["recipient"] = "Analyst"
				}
				writeRoutingResult(t, dir, []map[string]any{row})
				_, err := runner.readResult(context.Background(), dir, req)
				inEnum := slices.Contains(items.Properties.Type.Enum, action)
				switch {
				case offered && inEnum && err != nil:
					t.Fatalf("schema offers routing on %s but decoder rejected it: %v", action, err)
				case !offered && !errors.Is(err, errRoleAction):
					t.Fatalf("routing on %s decoded without schema offer: %v", action, err)
				case offered && action == "queue_work_item" && !inEnum && !errors.Is(err, errRoleAction):
					t.Fatalf("routing accepted on a work item this turn cannot offer: %v", err)
				}
				if offered && inEnum {
					checked++
				}
			}
		})
	}
	if checked == 0 {
		t.Fatal("no offered routing cases were checked")
	}
	if !strings.Contains(newJobSchema(runtimeapi.Request{Role: "po", Kind: "review", ProjectID: "alpha", TaskID: "child", ModelSelection: true}), `"effort":{"type":"string"}`) {
		t.Fatal("ordinary review lost its routing fields")
	}
}
