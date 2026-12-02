package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPlanRowDecisionNativeIsolationAndTypedIntent(t *testing.T) {
	r, req, dir := setup(t)
	req.Role, req.Kind, req.ProjectID, req.TaskID = "po", "assignment", "project", "parent"
	req.InitialProjectPlan = true
	oldInstructions := req.Instructions
	if rendered := prompt(req); !strings.Contains(rendered, "request_plan_decision") || !strings.Contains(rendered, "Task instructions:\n"+oldInstructions) ||
		strings.Index(rendered, "request_plan_decision") > strings.Index(rendered, "Task instructions:\n") {
		t.Fatalf("guidance was not prefixed to untouched brief")
	}
	schemaCheck(t, newJobSchema(req), `(.properties.actions.items.properties.type.enum | index("request_plan_decision") != null) and .properties.actions.items.properties.plan_decision_evidence.enum == ["","visual"]`)
	intent := `{"text":"","actions":[{"type":"request_plan_decision","project":"project","title":"Choose","body":"Choose option A or B.","recipient":"","task":"","reply_to":"","depends_on":[],"plan_key":"blocked","plan_decision_evidence":"visual"}],"attachments":[]}`
	got, err := readRaw(t, req, intent)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].PlanKey != "blocked" || got.Actions[0].PlanDecisionEvidence != "visual" {
		t.Fatalf("typed intent %+v: %v", got, err)
	}
	req.InitialProjectPlan = false
	if _, err := readRaw(t, req, intent); err == nil {
		t.Fatal("intent accepted outside plan scope")
	}
	req.Kind = runtimeapi.PlanRowDecisionKind
	req.Context = []runtimeapi.Message{{ID: "evidence", Role: "po", Sender: req.AgentID, Text: "Concrete choice A or B."}}
	schemaCheck(t, newJobSchema(req), `.properties.actions.items.properties.type.enum == ["request_approval"] and .properties.actions.maxItems == 1 and .properties.attachments.maxItems == 0 and .properties.actions.items.properties.task.enum == [""] and .properties.actions.items.properties.reply_to.enum == [""]`)
	argsFile := filepath.Join(dir, "args")
	t.Setenv("FAKE_ARGS", argsFile)
	t.Setenv("FAKE_RESULT", `{"text":"","actions":[{"type":"request_approval","project":"project","title":"Choose","body":"Choose option A or B.","recipient":"","task":"","reply_to":"","depends_on":[]}],"attachments":[]}`)
	got, err = r.Execute(context.Background(), req)
	if err != nil || len(got.Actions) != 1 {
		t.Fatalf("decision result %+v: %v", got, err)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(data) + "\n"
	for _, want := range []string{"\n--sandbox\nread-only\n", "\n--ignore-user-config\n", "\n--disable\nshell_tool\n", "\nweb_search=\"disabled\"\n", "\n--disable\nmulti_agent_v2\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %q", want)
		}
	}
	req.Kind = runtimeapi.PlanRowAnswerKind
	if _, err := readRaw(t, req, intent); err == nil {
		t.Fatal("answer proposed an additional action")
	}
	if _, err := readRaw(t, req, `{"text":"Acknowledged option B.","actions":[],"attachments":[]}`); err != nil {
		t.Fatal(err)
	}
	scopedQueue := `{"text":"","actions":[{"type":"queue_work_item","project":"project","title":"","body":"","recipient":"","task":"","reply_to":"","depends_on":[]}],"attachments":[]}`
	if _, err := readRaw(t, req, scopedQueue); err == nil {
		t.Fatal("unapproved answer picks a row")
	}
	req.PlanRowAnswerAuthorized = true
	if got, err := readRaw(t, req, scopedQueue); err != nil || len(got.Actions) != 1 {
		t.Fatalf("approved exact action %+v: %v", got, err)
	}
	if _, err := readRaw(t, req, strings.Replace(scopedQueue, `"recipient":""`, `"recipient":"arbitrary worker"`, 1)); err == nil {
		t.Fatal("answer changed worker")
	}

}
