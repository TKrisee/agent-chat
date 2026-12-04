package codexruntime

import (
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRestrictedNativeOutputSchemasAreStrict(t *testing.T) {
	base := runtimeapi.Request{Role: "po", ProjectID: "fixture"}
	for _, tc := range []struct {
		role, kind, task string
	}{
		{"po", runtimeapi.AcceptedReportFeedbackKind, ""},
		{"po", runtimeapi.AcceptedReportFeedbackAnswerKind, ""},
		{"po", runtimeapi.ProjectReportDecisionAssessmentKind, "task"},
		{"po", runtimeapi.LocalHoldAnswerAssessmentKind, "task"},
		{"root", runtimeapi.LocalHoldDecisionReviewKind, "task"},
		{"root", runtimeapi.RootProductChoiceAnswerKind, ""},
		{"root", "project_report", "task"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			req := base
			req.Role, req.Kind, req.TaskID = tc.role, tc.kind, tc.task
			req.Context = []runtimeapi.Message{{Attachments: []runtimeapi.AttachmentRef{{ID: "a552eb9f-c530-4c51-b5ea-d66c34710a10"}}}}
			schema := newJobSchema(req)
			schemaCheck(t, schema, `(.type == "object") and all(.. | objects | select(.type == "object");
				.additionalProperties == false and ((.properties | keys) == (.required | sort)))`)
			if runtimeapi.IsAcceptedReportFeedback(req.Kind) {
				schemaCheck(t, schema, `(.properties.actions.items.properties | has("reuse_workspace_job") | not) and .properties.attachments.maxItems == 0`)
			}
			if req.Kind == runtimeapi.AcceptedReportFeedbackKind {
				schemaCheck(t, schema, `.properties.actions.maxItems == 1 and
					(.properties.actions.items.properties.type.enum == ["request_product_choice"]) and
					.properties.actions.items.properties.product_choice.type == "object"`)
			}
		})
	}
}
