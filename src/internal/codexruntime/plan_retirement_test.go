package codexruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPlanRetirementCorrectionNativeIsolation(t *testing.T) {
	r, req, dir := setup(t)
	r.setupState.Source = "managed"
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "po_followup", "project", "parent"
	req.PlanRetirementOnly = true
	req.PlanRetirementRows = []runtimeapi.PlanRetirementRow{{Reference: retirementRef, Title: "Earlier row", Status: "blocked", Reason: "Evidence."}}
	argsPath := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsPath)
	t.Setenv("FAKE_RESULT", `{"text":"No decision.","actions":[],"attachments":[]}`)
	if _, err := r.Execute(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--sandbox\nread-only\n", "\n--disable\napps\n", "\n--disable\nmulti_agent\n", "\n--disable\nmulti_agent_v2\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Contains(args, "\n--enable\nmulti_agent_v2\n") {
		t.Fatal("correction enabled native helpers")
	}
}

const retirementRef = "a552eb9f-c530-4c51-b5ea-d66c34710a10/0"

func retirementRequest(t *testing.T) runtimeapi.Request {
	t.Helper()
	return runtimeapi.Request{
		ID: "job", AgentID: "po", Role: "po", Kind: "po_followup",
		ProjectID: "project", TaskID: "parent", Workspace: t.TempDir(), Instructions: "Review the verified disposition.",
		PlanRetirementRows: []runtimeapi.PlanRetirementRow{
			{Reference: retirementRef, Title: "Earlier row", Status: "blocked", Reason: "Evidence \"quoted\".\nSecond line."},
		},
	}
}

func TestPlanRetirementSchemaAndRequestScope(t *testing.T) {
	req := retirementRequest(t)
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	ordinary := req
	ordinary.InitialProjectPlan = true
	ordinary.ReplanPlanRows = []runtimeapi.ReplanPlanRow{{Reference: "other-plan/queue-key", Title: "Eligible predecessor"}}
	schemaCheck(t, newJobSchema(ordinary), `(.properties.actions.items.properties.type.enum|index("retire_plan_row") != null) and (.properties.actions.items.properties.type.enum|index("queue_work_item") != null) and (.properties.actions.items.required|index("plan_predecessor") != null) and `+strictItems)
	text := prompt(ordinary)
	if !strings.Contains(text, retirementRef) || !strings.Contains(text, "other-plan/queue-key") || !strings.Contains(text, `reason="Evidence \"quoted\".\nSecond line."`) {
		t.Fatal("ordinary planning lost scoped quoted retirement or reconsideration rows")
	}

	req.PlanRetirementOnly = true
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, newJobSchema(req), `(.properties.actions.items.properties.type.enum|sort)==["report","report_progress","retire_plan_row"] and .properties.attachments.maxItems == 0 and `+strictItems)
	schemaCheck(t, newJobSchema(req), `all(.properties.actions.items.properties | .task,.reply_to; .enum == [""])`)
	if text := prompt(req); !strings.Contains(text, "final report") || strings.Contains(text, trackerStewardshipGuidance) || strings.Contains(text, "Use queue_work_item for independent") {
		t.Fatal("correction received unrelated planning or tracker instructions")
	}

	for name, modify := range map[string]func(*runtimeapi.Request){
		"root":         func(r *runtimeapi.Request) { r.Role = "root" },
		"group":        func(r *runtimeapi.Request) { r.Kind = "project_message" },
		"fast":         func(r *runtimeapi.Request) { r.FastHandoff = true },
		"receipt only": func(r *runtimeapi.Request) { r.ChildReceiptOnly = true },
		"report only":  func(r *runtimeapi.Request) { r.ReportOnly = true },
		"independent":  func(r *runtimeapi.Request) { r.IndependentParentOutcome = true },
		"correction with planning": func(r *runtimeapi.Request) {
			r.PlanRetirementOnly = true
			r.InitialProjectPlan = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := retirementRequest(t)
			modify(&bad)
			if validate(bad) == nil || strings.Contains(newJobSchema(bad), "\"retire_plan_row\"") {
				t.Fatal("retirement escaped its mode")
			}
		})
	}
	req.PlanRetirementRows[0].Reference = "a552eb9f-c530-4c51-b5ea-d66c34710a10/01"
	if validate(req) == nil {
		t.Fatal("noncanonical ordinal accepted")
	}
}

func TestPlanRetirementDecodeScopeAndCorrectionOrder(t *testing.T) {
	req := retirementRequest(t)
	retire := fmt.Sprintf(`{"type":"retire_plan_row","project":"project","title":"","body":"Verified successor covers this row.","recipient":"","task":"","reply_to":"","depends_on":[],"plan_predecessor":%q}`, retirementRef)
	report := `{"type":"report","project":"project","title":"","body":"Verified final evidence.","recipient":"root","task":"","reply_to":"","depends_on":[],"plan_predecessor":""}`
	progress := strings.Replace(report, `"type":"report"`, `"type":"report_progress"`, 1)
	queue := strings.Replace(report, `"type":"report"`, `"type":"queue_work_item"`, 1)
	output := func(actions string) string { return `{"text":"","actions":[` + actions + `],"attachments":[]}` }
	if got, err := readRaw(t, req, output(retire)); err != nil || len(got.Actions) != 1 || got.Actions[0].PlanPredecessor != retirementRef {
		t.Fatalf("ordinary retirement action lost: %+v %v", got.Actions, err)
	}
	withoutOffer := req
	withoutOffer.PlanRetirementRows = nil
	if _, err := readRaw(t, withoutOffer, output(retire)); err != errRoleAction {
		t.Fatalf("unoffered retirement: %v", err)
	}
	req.PlanRetirementOnly = true
	liveReport := strings.Replace(strings.Replace(report, `"task":""`, `"task":"`+req.TaskID+`"`, 1), `"title":""`, `"title":"Closeout"`, 1)
	_, err := readRaw(t, req, output(retire+","+liveReport))
	if err != errRoleAction {
		t.Fatalf("nonempty bound task accepted: %v", err)
	}
	titledReport := strings.Replace(report, `"title":""`, `"title":"Closeout"`, 1)
	if _, err = readRaw(t, req, output(retire+","+titledReport)); err != nil {
		t.Fatalf("titled blank-task report rejected: %v", err)
	}
	foreignReport := strings.Replace(liveReport, req.TaskID, "foreign-task", 1)
	if _, err = readRaw(t, req, output(retire+","+foreignReport)); err != errRoleAction {
		t.Fatalf("foreign task accepted: %v", err)
	}
	withReply := strings.Replace(liveReport, `"reply_to":""`, `"reply_to":"foreign-message"`, 1)
	if _, err = readRaw(t, req, output(retire+","+withReply)); err != errRoleAction {
		t.Fatalf("reply accepted: %v", err)
	}
	for _, action := range []string{"", progress, retire + "," + report} {
		if _, err := readRaw(t, req, output(action)); err != nil {
			t.Fatalf("authorized correction failed: %v", err)
		}
	}
	for _, action := range []string{
		strings.Replace(retire, retirementRef, "a552eb9f-c530-4c51-b5ea-d66c34710a10/1", 1) + "," + report,
		strings.Replace(retire, `"project":"project"`, `"project":"foreign"`, 1) + "," + report,
		strings.Replace(retire, "Verified successor covers this row.", " ", 1) + "," + report,
		strings.Replace(retire, `"depends_on":[]`, `"depends_on":["other"]`, 1) + "," + report,
		retire, report, retire + "," + progress, report + "," + retire, retire + "," + progress + "," + report, queue,
	} {
		if _, err := readRaw(t, req, output(action)); err != errRoleAction {
			t.Fatalf("unsupported correction action accepted: %v", err)
		}
	}
	withAttachment := strings.Replace(output(retire+","+report), `"attachments":[]`, `"attachments":[{"path":"file","name":"file","media_type":"text/plain"}]`, 1)
	if _, err := readRaw(t, req, withAttachment); err != errRoleAction {
		t.Fatalf("correction attachment accepted: %v", err)
	}
}

func TestPlanRetirementOptionalFingerprint(t *testing.T) {
	req := retirementRequest(t)
	offered := fingerprint(req)
	req.PlanRetirementOnly = true
	correction := fingerprint(req)
	if correction == offered {
		t.Fatal("correction mode did not bind journal identity")
	}
	req.PlanRetirementRows[0].Reason = "Different verified reason."
	if fingerprint(req) == correction {
		t.Fatal("offered retirement evidence did not bind journal identity")
	}
	req.PlanRetirementOnly = false
	req.PlanRetirementRows = nil
	legacy := fingerprint(req)
	req.PlanRetirementRows = []runtimeapi.PlanRetirementRow{}
	if fingerprint(req) != legacy || strings.Contains(newJobSchema(req), "\"retire_plan_row\"") {
		t.Fatal("empty retirement changed legacy request")
	}
}
