package codexruntime

import (
	"context"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSnapshotStaffingNativeScope(t *testing.T) {
	const raw = `{"text":"","actions":[{"type":"reassign_snapshot_row","project":"alpha","task":"generalist","recipient":"specialist","title":"INL-1234","body":"r1"}],"attachments":[]}`
	for _, tc := range []struct {
		name, kind, output string
		want               bool
	}{
		{"staffing", runtimeapi.SnapshotStaffingKind, raw, true},
		{"ordinary followup cannot claim staffing authority", "po_followup", raw, false},
		{"foreign project", runtimeapi.SnapshotStaffingKind, strings.Replace(raw, "alpha", "other", 1), false},
		{"workspace edit", runtimeapi.SnapshotStaffingKind, strings.Replace(raw, `"body":"r1"`, `"body":"r1","reuse_workspace_job":"prior"`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, req, _ := setup(t)
			req.Role, req.Kind, req.ProjectID, req.TaskID = "po", tc.kind, "alpha", "parent"
			if req.Kind == runtimeapi.SnapshotStaffingKind {
				schemaCheck(t, newJobSchema(req), `.properties.actions.items.properties.type.enum == ["reassign_snapshot_row"] and .properties.attachments.maxItems == 0`)
			}
			t.Setenv("FAKE_RESULT", tc.output)
			result, err := r.Execute(context.Background(), req)
			if tc.want && (err != nil || len(result.Actions) != 1 || !runtimeapi.SnapshotStaffingActionShape(result.Actions[0])) {
				t.Fatalf("staffing decode: %v %v", result.Actions, err)
			}
			if !tc.want && err == nil {
				t.Fatal("out-of-scope staffing result accepted")
			}
		})
	}
}
