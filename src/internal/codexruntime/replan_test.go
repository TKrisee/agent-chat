package codexruntime

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func replanPORequest(t *testing.T) runtimeapi.Request {
	t.Helper()
	return runtimeapi.Request{
		ID: "run", AgentID: "po", Role: "po", Kind: "assignment", ProjectID: "project", TaskID: "task",
		Workspace: t.TempDir(), Instructions: "plan", InitialProjectPlan: true,
		ReplanPlanRows: []runtimeapi.ReplanPlanRow{
			{Reference: "job-1/a", Title: "Prior art", ExternalIssueSource: "linear", ExternalIssueID: "INL-1", ExternalIssueRole: "art"},
			{Reference: "job-1/b", Title: "Prior review"},
		},
	}
}

func schemaCheck(t *testing.T, schema, filter string) {
	t.Helper()
	cmd := exec.Command("jq", "-e", filter)
	cmd.Stdin = strings.NewReader(schema)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("schema %s: %v %s", filter, err, out)
	}
}

func readRaw(t *testing.T, req runtimeapi.Request, raw string) (runtimeapi.Result, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	return r.readResult(context.Background(), dir, req)
}

const strictItems = `(.properties.actions.items.required|sort)==(.properties.actions.items.properties|keys|sort)`

func TestReplanContractJSONTags(t *testing.T) {
	data, err := json.Marshal(runtimeapi.Request{ReplanPlanRows: []runtimeapi.ReplanPlanRow{{Reference: "j/k", Title: "T", ExternalIssueSource: "s", ExternalIssueID: "i", ExternalIssueRole: "r"}}})
	if err != nil || !strings.Contains(string(data), `"replan_plan_rows":[{"reference":"j/k","title":"T","external_issue_source":"s","external_issue_id":"i","external_issue_role":"r"}]`) {
		t.Fatalf("request tags: %s %v", data, err)
	}
	data, err = json.Marshal(runtimeapi.Action{ReplanFromTask: "prior", PlanPredecessor: "j/k"})
	if err != nil || !strings.Contains(string(data), `"replan_from_task":"prior"`) || !strings.Contains(string(data), `"plan_predecessor":"j/k"`) {
		t.Fatalf("action tags: %s %v", data, err)
	}
	data, _ = json.Marshal(runtimeapi.Action{})
	if strings.Contains(string(data), "replan_from_task") || strings.Contains(string(data), "plan_predecessor") {
		t.Fatalf("empty fields not omitted: %s", data)
	}
}

func TestRootReplanFromTaskSchemaPromptAndDecode(t *testing.T) {
	root := runtimeapi.Request{Role: "root", Kind: "operator_message"}
	schemaCheck(t, newJobSchema(root), `.properties.actions.items.properties.replan_from_task.type == "string" and (.properties.actions.items.required | index("replan_from_task") != null) and `+strictItems)
	if !strings.Contains(prompt(root), "set replan_from_task on that delegate") {
		t.Fatal("missing Root replan guidance")
	}
	for _, other := range []runtimeapi.Request{
		{Role: "root", Kind: "approval_approved"},
		{Role: "root", Kind: "task_blocked", ProjectID: "p", TaskID: "t", LocalHoldSupervisor: true},
		{Role: "root", Kind: "root_backlog", ProjectID: "p", TaskID: "t"},
		{Role: "po", Kind: "assignment", ProjectID: "p", TaskID: "t", InitialProjectPlan: true},
		{Role: "worker", Kind: "work"},
	} {
		if strings.Contains(newJobSchema(other), "replan_from_task") || strings.Contains(prompt(other), "replan_from_task") {
			t.Fatalf("%s/%s exposed replan_from_task", other.Role, other.Kind)
		}
	}
	if strings.Contains(outputSchema, "replan_from_task") || strings.Contains(outputSchema, "plan_predecessor") {
		t.Fatal("base schema changed")
	}

	delegate := `{"text":"","actions":[{"type":"delegate","project":"p","title":"Replan","body":"Brief","recipient":"","task":"","reply_to":"","depends_on":[],"replan_from_task":"prior-parent"}],"attachments":[]}`
	result, err := readRaw(t, root, delegate)
	if err != nil || len(result.Actions) != 1 || result.Actions[0].ReplanFromTask != "prior-parent" || result.Actions[0].Task != "" {
		t.Fatalf("delegate binding lost: %+v %v", result, err)
	}
	legacy := `{"text":"","actions":[{"type":"delegate","project":"p","title":"Work","body":"Brief","recipient":""}],"attachments":[]}`
	if result, err = readRaw(t, root, legacy); err != nil || result.Actions[0].ReplanFromTask != "" {
		t.Fatalf("legacy delegate: %+v %v", result, err)
	}
	empty := strings.Replace(delegate, `"prior-parent"`, `""`, 1)
	if _, err = readRaw(t, runtimeapi.Request{Role: "root", Kind: "root_backlog", ProjectID: "p", TaskID: "t"}, empty); err != nil {
		t.Fatalf("empty binding rejected in another mode: %v", err)
	}
	for name, tc := range map[string]struct {
		req runtimeapi.Request
		raw string
	}{
		"create_project": {root, strings.Replace(delegate, `"type":"delegate"`, `"type":"create_project"`, 1)},
		"backlog":        {runtimeapi.Request{Role: "root", Kind: "root_backlog", ProjectID: "p", TaskID: "t"}, delegate},
		"approval":       {runtimeapi.Request{Role: "root", Kind: "approval_approved"}, delegate},
		"hold":           {runtimeapi.Request{Role: "root", Kind: "task_blocked", ProjectID: "p", TaskID: "t", LocalHoldSupervisor: true}, delegate},
		"po":             {runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "p", TaskID: "t", InitialProjectPlan: true}, `{"text":"","actions":[{"type":"queue_work_item","project":"p","title":"W","body":"B","recipient":"w","replan_from_task":"prior"}],"attachments":[]}`},
	} {
		if _, err := readRaw(t, tc.req, tc.raw); err != errRoleAction {
			t.Fatalf("%s accepted replan_from_task: %v", name, err)
		}
	}
}

func TestPOPlanPredecessorValidationAndIdentity(t *testing.T) {
	req := replanPORequest(t)
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	legacy := req
	legacy.ReplanPlanRows = nil
	if fingerprint(req) == fingerprint(legacy) {
		t.Fatal("offered rows did not bind journal identity")
	}
	for i := 0; i < 5; i++ {
		changed := req
		changed.ReplanPlanRows = append([]runtimeapi.ReplanPlanRow(nil), req.ReplanPlanRows...)
		row := &changed.ReplanPlanRows[0]
		field := []*string{&row.Reference, &row.Title, &row.ExternalIssueSource, &row.ExternalIssueID, &row.ExternalIssueRole}[i]
		*field += "x"
		if fingerprint(changed) == fingerprint(req) {
			t.Fatalf("row field %d did not bind journal identity", i)
		}
	}
	changed := req
	changed.ReplanPlanRows = append([]runtimeapi.ReplanPlanRow(nil), req.ReplanPlanRows...)
	changed.ReplanPlanRows[0].UnresolvedPredecessors = []string{"job-1/b"}
	if fingerprint(changed) == fingerprint(req) {
		t.Fatal("unresolved predecessor missing from fingerprint")
	}
	if !strings.Contains(prompt(changed), `unresolved_predecessor row="job-1/a" reference="job-1/b"`) {
		t.Fatal("unresolved predecessor missing from prompt")
	}
	invalid := map[string]func(*runtimeapi.Request){
		"no planning": func(r *runtimeapi.Request) { r.InitialProjectPlan = false },
		"isolated":    func(r *runtimeapi.Request) { *r = isolatedAssignmentRequest(*r) },
		"review":      func(r *runtimeapi.Request) { r.Kind = "review"; r.InitialProjectPlan = false },
		"fast":        func(r *runtimeapi.Request) { r.Kind = "po_continue"; r.FastHandoff = true },
		"root": func(r *runtimeapi.Request) {
			r.Role = "root"
			r.Kind = "operator_message"
			r.InitialProjectPlan = false
		},
		"no slash":      func(r *runtimeapi.Request) { r.ReplanPlanRows[0].Reference = "job-1" },
		"empty job":     func(r *runtimeapi.Request) { r.ReplanPlanRows[0].Reference = "/a" },
		"empty item":    func(r *runtimeapi.Request) { r.ReplanPlanRows[0].Reference = "job-1/" },
		"padded":        func(r *runtimeapi.Request) { r.ReplanPlanRows[0].Reference = " job-1/a" },
		"duplicate":     func(r *runtimeapi.Request) { r.ReplanPlanRows[1].Reference = "job-1/a" },
		"partial issue": func(r *runtimeapi.Request) { r.ReplanPlanRows[1].ExternalIssueID = "INL-2" },
		"offered binding": func(r *runtimeapi.Request) {
			*r = isolatedAssignmentRequest(*r)
			r.ReplanPlanRows = nil
			r.IsolatedReadyActions[0].PlanPredecessor = "job-1/a"
		},
		"offered replan": func(r *runtimeapi.Request) {
			*r = isolatedAssignmentRequest(*r)
			r.ReplanPlanRows = nil
			r.IsolatedReadyActions[0].ReplanFromTask = "prior"
		},
	}
	for name, mutate := range invalid {
		r := replanPORequest(t)
		mutate(&r)
		if validate(r) == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	maxed := replanPORequest(t)
	maxed.ReplanPlanRows = manyRows(80)
	if err := validate(maxed); err != nil {
		t.Fatalf("valid rows rejected: %v", err)
	}
}

func manyRows(n int) []runtimeapi.ReplanPlanRow {
	rows := make([]runtimeapi.ReplanPlanRow, n)
	for i := range rows {
		rows[i] = runtimeapi.ReplanPlanRow{Reference: "job/" + strconv.Itoa(i), Title: "T"}
	}
	return rows
}

func TestPOPlanPredecessorSchemaAndPrompt(t *testing.T) {
	req := replanPORequest(t)
	schemaCheck(t, newJobSchema(req), `.properties.actions.items.properties.plan_predecessor.type == "string" and (.properties.actions.items.required | index("plan_predecessor") != null and index("plan_key") != null) and `+strictItems)
	for _, mode := range []runtimeapi.Request{
		{Role: "po", Kind: "assignment", ProjectID: "project", TaskID: "task", InitialProjectPlan: true},
		isolatedAssignmentRequest(runtimeapi.Request{ProjectID: "project", TaskID: "task", ReplanPlanRows: req.ReplanPlanRows}),
	} {
		if strings.Contains(newJobSchema(mode), "plan_predecessor") || strings.Contains(prompt(mode), "plan_predecessor") {
			t.Fatal("plan_predecessor exposed outside ordinary replan planning")
		}
	}
	p := prompt(req)
	for _, want := range []string{
		`prior_row reference="job-1/a" title="Prior art" external_issue_source="linear" external_issue_id="INL-1" external_issue_role="art"`,
		`prior_row reference="job-1/b" title="Prior review" external_issue_source="" external_issue_id="" external_issue_role=""`,
		"Cite only an offered reference",
		"declare every prerequisite again in depends_on using plan_key values from this new plan",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
}

func TestPOPlanPredecessorDecode(t *testing.T) {
	req := replanPORequest(t)
	raw := `{"text":"","actions":[` +
		`{"type":"queue_work_item","project":"project","title":"Art","body":"Brief","recipient":"worker","task":"","reply_to":"","depends_on":[],"external_issue_source":"linear","external_issue_id":"INL-1","external_issue_role":"art","plan_key":"art","plan_blocked_reason":"","plan_predecessor":"job-1/a"},` +
		`{"type":"queue_work_item","project":"project","title":"Review","body":"Brief","recipient":"worker","task":"","reply_to":"","depends_on":["art"],"external_issue_source":"","external_issue_id":"","external_issue_role":"","plan_key":"review","plan_blocked_reason":"","plan_predecessor":"job-9/unoffered"},` +
		`{"type":"queue_work_item","project":"project","title":"New","body":"Brief","recipient":"worker","task":"","reply_to":"","depends_on":[],"external_issue_source":"","external_issue_id":"","external_issue_role":"","plan_key":"new","plan_blocked_reason":"","plan_predecessor":""},` +
		`{"type":"report_progress","project":"","title":"","body":"Replanning","recipient":"","task":"","reply_to":"","depends_on":[],"plan_predecessor":""}` +
		`],"attachments":[]}`
	result, err := readRaw(t, req, raw)
	if err != nil || len(result.Actions) != 4 {
		t.Fatalf("ordinary plan rejected: %+v %v", result, err)
	}
	// Membership is validated per row by the service, so an unoffered citation
	// reaches it intact and cannot reject its valid siblings here.
	if result.Actions[0].PlanPredecessor != "job-1/a" || result.Actions[1].PlanPredecessor != "job-9/unoffered" || result.Actions[2].PlanPredecessor != "" ||
		len(result.Actions[1].DependsOn) != 1 || result.Actions[1].DependsOn[0] != "art" || result.Actions[0].PlanKey != "art" || result.Actions[3].Type != "report_progress" {
		t.Fatalf("plan fields lost: %+v", result.Actions)
	}
	legacy := `{"text":"","actions":[{"type":"queue_work_item","project":"project","title":"W","body":"B","recipient":"worker","plan_key":"w"}],"attachments":[]}`
	if result, err = readRaw(t, req, legacy); err != nil || result.Actions[0].PlanPredecessor != "" {
		t.Fatalf("result without field: %+v %v", result, err)
	}

	cite := `{"type":"queue_work_item","project":"project","title":"W","body":"B","recipient":"worker","plan_key":"w","plan_predecessor":"job-1/a"}`
	noRows := req
	noRows.ReplanPlanRows = nil
	isolated := isolatedAssignmentRequest(runtimeapi.Request{ProjectID: "project", TaskID: "task"})
	for name, tc := range map[string]struct {
		req runtimeapi.Request
		raw string
	}{
		"progress":  {req, `{"text":"","actions":[{"type":"report_progress","project":"","title":"","body":"B","recipient":"","plan_predecessor":"job-1/a"}],"attachments":[]}`},
		"no rows":   {noRows, `{"text":"","actions":[` + cite + `],"attachments":[]}`},
		"isolated":  {isolated, `{"text":"","actions":[{"type":"queue_work_item","project":"","title":"Bounded work","body":"Worker-specific brief","recipient":"worker","external_issue_source":"tracker","external_issue_id":"P-1","external_issue_role":"review","plan_key":"new","plan_predecessor":"job-1/a"}],"attachments":[]}`},
		"parent":    {runtimeapi.Request{Role: "po", Kind: "po_followup", ProjectID: "project", TaskID: "task", IndependentParentOutcome: true}, `{"text":"","actions":[` + cite + `],"attachments":[]}`},
		"wrongtype": {req, `{"text":"","actions":[{"type":"queue_work_item","project":"project","title":"W","body":"B","recipient":"worker","plan_predecessor":7}],"attachments":[]}`},
	} {
		if _, err := readRaw(t, tc.req, tc.raw); err == nil {
			t.Fatalf("%s accepted plan_predecessor", name)
		}
	}
}
