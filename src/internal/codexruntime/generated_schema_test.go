package codexruntime

import (
	"context"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestGeneratedSchemaRoleAndCapabilityInventory(t *testing.T) {
	po := runtimeapi.Request{Role: "po", AgentID: "po", Kind: "assignment", ProjectID: "fixture", TaskID: "task"}
	root := runtimeapi.Request{Role: "root", AgentID: "root", Kind: "operator_message"}
	worker := runtimeapi.Request{Role: "worker", AgentID: "worker", Kind: "work", ProjectID: "fixture", TaskID: "task"}
	with := func(req runtimeapi.Request, fn func(*runtimeapi.Request)) runtimeapi.Request {
		fn(&req)
		return req
	}
	fixtures := map[string]runtimeapi.Request{
		"root general":              root,
		"root fast":                 with(root, func(r *runtimeapi.Request) { r.FastRouting = true }),
		"root project file handoff": with(root, func(r *runtimeapi.Request) { r.RootFileHandoffProject = "fixture" }),
		"root backlog delegation":   with(root, func(r *runtimeapi.Request) { r.Kind, r.ProjectID = "root_backlog", "fixture" }),
		"root scoped coordination":  with(root, func(r *runtimeapi.Request) { r.Kind, r.ProjectID, r.TaskID = "root_coordination", "fixture", "task" }),
		"root local intake":         with(root, func(r *runtimeapi.Request) { r.LocalCandidateIntake, r.ProjectID = true, "fixture" }),
		"root project report":       with(root, func(r *runtimeapi.Request) { r.Kind, r.ProjectID, r.TaskID = "project_report", "fixture", "task" }),
		"root project report with decision": with(root, func(r *runtimeapi.Request) {
			r.Kind, r.ProjectID, r.TaskID, r.ProjectReportDecisionRecorded = "project_report", "fixture", "task", true
		}),
		"root blocked": with(root, func(r *runtimeapi.Request) { r.Kind, r.ProjectID, r.TaskID = "task_blocked", "fixture", "task" }),
		"root blocked technical supervisor": with(root, func(r *runtimeapi.Request) {
			r.Kind, r.ProjectID, r.TaskID, r.LocalHoldSupervisor = "task_blocked", "fixture", "task", true
		}),
		"root approval callback": with(root, func(r *runtimeapi.Request) { r.Kind = "approval_approved" }),
		"root worker question": with(root, func(r *runtimeapi.Request) {
			r.Kind, r.ProjectID = runtimeapi.RootWorkerQuestionKind, "fixture"
			r.Context = []runtimeapi.Message{{ID: "question", Sender: "po", Role: "po"}}
		}),
		"worker work":                 worker,
		"worker with preview access":  with(worker, func(r *runtimeapi.Request) { r.OperatorPreviews = true }),
		"worker private conversation": with(worker, func(r *runtimeapi.Request) { r.Kind, r.TaskID = "operator_message", "" }),
		"local candidate worker":      with(worker, func(r *runtimeapi.Request) { r.LocalCandidateWork = true }),
		"retained checkout worker":    with(worker, func(r *runtimeapi.Request) { r.RetainedCheckoutWork = true }),
		"PO assignment":               po,
		"PO staffing handoff":         with(po, func(r *runtimeapi.Request) { r.FastHandoff = true }),
		"PO backlog selector":         with(po, func(r *runtimeapi.Request) { r.Kind = runtimeapi.BacklogPlanKind }),
		"PO snapshot staffing":        with(po, func(r *runtimeapi.Request) { r.Kind = runtimeapi.SnapshotStaffingKind }),
		"PO initial planning":         with(po, func(r *runtimeapi.Request) { r.InitialProjectPlan = true }),
		"PO model-evidence-workspace choice": with(po, func(r *runtimeapi.Request) {
			r.InitialProjectPlan, r.ModelSelection, r.ReferenceSelection, r.CleanWorkspaceSelection, r.TechnicalHoldSelection = true, true, true, true, true
		}),
		"PO scoped decision apply": with(po, func(r *runtimeapi.Request) { r.Kind, r.PODecisionAssignment = "approval_approved", true }),
		"PO local candidate": with(po, func(r *runtimeapi.Request) {
			r.IsolatedDirectAssignment, r.IsolatedOperatorIntake = true, true
			r.Context = []runtimeapi.Message{{}, {}, {}, {ID: "worker"}}
		}),
		"PO retained checkout approval": with(po, func(r *runtimeapi.Request) { r.RetainedCheckoutApproval = true }),
		"PO technical resolution":       with(po, func(r *runtimeapi.Request) { r.Kind, r.AllowTechnicalHoldResolution = "po_hold_investigation", true }),
		"PO independent review":         with(po, func(r *runtimeapi.Request) { r.Kind, r.IndependentReviewIsolation = "review", true }),
		"PO child receipt":              with(po, func(r *runtimeapi.Request) { r.Kind, r.ChildReceiptOnly = "review", true }),
		"PO independent continuation":   with(po, func(r *runtimeapi.Request) { r.Kind, r.IndependentPOContinuationIsolation = "po_continue", true }),
		"PO plan row asks":              with(po, func(r *runtimeapi.Request) { r.Kind = runtimeapi.PlanRowDecisionKind }),
		"PO plan row answer":            with(po, func(r *runtimeapi.Request) { r.Kind, r.PlanRowAnswerAuthorized = runtimeapi.PlanRowAnswerKind, true }),
	}
	for name, req := range fixtures {
		t.Run(name, func(t *testing.T) {
			if err := validateGeneratedSchema(context.Background(), "jq", req, newJobSchema(req)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGeneratedSchemaGuardRejectsDriftBeforeProviderLaunch(t *testing.T) {
	req := runtimeapi.Request{Role: "worker", Kind: "work", ProjectID: "fixture", TaskID: "task"}
	schema := newJobSchema(req)
	for name, changed := range map[string]string{
		"optional declared property": strings.Replace(schema, `"type","project","title"`, `"type","title"`, 1),
		"foreign offered action":     strings.Replace(schema, `"enum":["post_group"]`, `"enum":["delegate"]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if changed == schema {
				t.Fatal("fixture did not create schema drift")
			}
			if err := validateGeneratedSchema(context.Background(), "jq", req, changed); err == nil {
				t.Fatal("invalid provider schema passed the launch guard")
			}
		})
	}
}
