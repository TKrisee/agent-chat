package codexruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func isolatedAssignmentRequest(req runtimeapi.Request) runtimeapi.Request {
	req.Role, req.Kind = "po", "assignment"
	req.Context = []runtimeapi.Message{{ID: "root-message", Sender: "root", Role: "root", Text: "Current assigned brief"}}
	req.IsolatedDirectAssignment, req.InitialProjectPlan = true, true
	req.IsolatedReadyActions = []runtimeapi.Action{{
		Type: "queue_work_item", Title: "Bounded work", Body: "Worker-specific brief", Recipient: "worker",
		ExternalIssueSource: "tracker", ExternalIssueID: "P-1", ExternalIssueRole: "review", PlanKey: "new",
	}}
	return req
}

func TestIsolatedDirectAssignmentNativeProfile(t *testing.T) {
	r, req, dir := setup(t)
	r.setupState.Source = "managed"
	req = isolatedAssignmentRequest(req)
	ordinary := req
	ordinary.IsolatedDirectAssignment = false
	ordinary.IsolatedReadyActions = nil
	withoutRows := req
	withoutRows.IsolatedReadyActions = nil
	if fingerprint(withoutRows) == fingerprint(ordinary) {
		t.Fatal("isolated mode did not bind the journal identity")
	}
	if fingerprint(req) == fingerprint(withoutRows) {
		t.Fatal("offered rows did not bind the journal identity")
	}
	changed := req
	changed.IsolatedReadyActions = append([]runtimeapi.Action(nil), req.IsolatedReadyActions...)
	changed.IsolatedReadyActions[0].Body = "Different brief"
	if fingerprint(changed) == fingerprint(req) || !strings.Contains(prompt(withoutRows), "No verified ready plan rows are supplied. Do not queue work.") {
		t.Fatal("changed or absent ready rows did not affect the native input")
	}
	argsPath := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	t.Setenv("FAKE_RESULT", `{"text":"","actions":[{"type":"queue_work_item","project":"","title":"Bounded work","body":"Worker-specific brief","recipient":"worker","external_issue_source":"tracker","external_issue_id":"P-1","external_issue_role":"review","plan_key":"new"}],"attachments":[]}`)
	result, err := r.Execute(context.Background(), req)
	if err != nil || len(result.Actions) != 1 || result.Actions[0].PlanKey != "new" {
		t.Fatalf("isolated assignment lost its planned work: %v", err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--cd\n" + req.Workspace + "\n", "\n--ephemeral\n", "\n--sandbox\nread-only\n", "\n--ignore-user-config\n", "\n--disable\napps\n", "\n--disable\nmulti_agent\n", "\n--disable\nmulti_agent_v2\n", "\n-c\nproject_doc_max_bytes=0\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing isolated option %q", want)
		}
	}
	for _, forbidden := range []string{"\n--enable\n", "\n--add-dir\n"} {
		if strings.Contains(args, forbidden) {
			t.Fatalf("unexpected isolated option %q", forbidden)
		}
	}
	input, err := os.ReadFile(os.Getenv("FAKE_INPUT"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(input), "Current assigned brief") || !strings.Contains(string(input), `type="queue_work_item" project="" title="Bounded work" body="Worker-specific brief" recipient="worker" external_issue_source="tracker" external_issue_id="P-1" external_issue_role="review" plan_key="new"`) || strings.Contains(string(input), "You may use helpers") || strings.Contains(string(input), "may identify the exact prior work job") {
		t.Fatal("isolated prompt did not preserve the current assignment boundary")
	}
	if _, state, err := r.Recover(context.Background(), ordinary); state != runtimeapi.Unknown || err == nil {
		t.Fatalf("ordinary request recovered isolated journal: %v, %v", state, err)
	}
}

func TestIsolatedDirectAssignmentRejectsUnscopedInput(t *testing.T) {
	r, req, _ := setup(t)
	req = isolatedAssignmentRequest(req)
	for _, tc := range []struct {
		name   string
		change func(*runtimeapi.Request)
	}{
		{"worker", func(r *runtimeapi.Request) { r.Role = "worker" }},
		{"continuation", func(r *runtimeapi.Request) { r.Kind = "po_followup" }},
		{"ready input in ordinary mode", func(r *runtimeapi.Request) { r.IsolatedDirectAssignment = false }},
		{"ready input without plan", func(r *runtimeapi.Request) { r.InitialProjectPlan = false }},
		{"ready input for unrelated project", func(r *runtimeapi.Request) { r.IsolatedReadyActions[0].Project = "other" }},
		{"ready input with dependency", func(r *runtimeapi.Request) { r.IsolatedReadyActions[0].DependsOn = []string{"prerequisite"} }},
		{"unbound", func(r *runtimeapi.Request) { r.TaskID = "" }},
		{"reference selection", func(r *runtimeapi.Request) { r.ReferenceSelection = true }},
		{"hold", func(r *runtimeapi.Request) { r.LocalHoldSupervisor = true }},
		{"old context", func(r *runtimeapi.Request) { r.Context = append(r.Context, runtimeapi.Message{ID: "old"}) }},
		{"wrong author role", func(r *runtimeapi.Request) { r.Context[0].Role = "po" }},
		{"wrong author", func(r *runtimeapi.Request) { r.Context[0].Sender = "other" }},
		{"input attachment", func(r *runtimeapi.Request) { r.Context[0].Attachments = []runtimeapi.AttachmentRef{{ID: "old"}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := req
			candidate.Context = append([]runtimeapi.Message(nil), req.Context...)
			candidate.IsolatedReadyActions = append([]runtimeapi.Action(nil), req.IsolatedReadyActions...)
			tc.change(&candidate)
			if _, err := r.Execute(context.Background(), candidate); err == nil || launchCount(t) != 0 {
				t.Fatalf("unscoped input reached native launch: %v", err)
			}
		})
	}
}

func TestIsolatedDirectAssignmentResultBoundary(t *testing.T) {
	r, req, dir := setup(t)
	req = isolatedAssignmentRequest(req)
	schema := exec.Command("jq", "-e", `.properties | (.actions.items.properties.type.enum | sort) == ["queue_work_item","report_progress"] and .attachments.maxItems == 0 and (.actions.items.required | index("plan_key") != null) and (.actions.items.properties | has("reuse_workspace_job") | not)`)
	schema.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := schema.CombinedOutput(); err != nil {
		t.Fatalf("isolated result schema: %v %s", err, out)
	}
	for _, tc := range []struct {
		name, actions, attachments string
		wantErr                    error
	}{
		{"staffing", `[{"type":"create_worker","project":"project","title":"Extra","body":"","recipient":""}]`, `[]`, errRoleAction},
		{"hold", `[{"type":"hold_task","project":"project","title":"","body":"wait","recipient":""}]`, `[]`, errRoleAction},
		{"attachment", `[]`, `[{"path":"unrelated","name":"Evidence","media_type":"text/plain"}]`, errRoleAction},
		{"row-local input", `[{"type":"report_progress","project":"project","title":"","body":"Scoped progress","recipient":""},{"type":"queue_work_item","project":"project","title":"Work","body":"Brief","recipient":"worker","model":"unsupported","external_issue_id":"P-1"}]`, `[]`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"text":"","actions":` + tc.actions + `,"attachments":` + tc.attachments + `}`
			if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			result, err := r.readResult(context.Background(), dir, req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("decode error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && (len(result.Actions) != 2 || result.Actions[1].Model != "unsupported" || result.Actions[1].ExternalIssueID != "P-1") {
				t.Fatal("malformed optional fields were lost before service validation")
			}
		})
	}
}
