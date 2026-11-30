package codexruntime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func backlogPlanRequest(t *testing.T, issueCount int) runtimeapi.Request {
	t.Helper()
	req := runtimeapi.Request{
		ID: "job", AgentID: "po", Role: "po", ProjectID: "project", Kind: runtimeapi.BacklogPlanKind,
		Workspace: t.TempDir(), Instructions: "Use the pinned assignment.",
		BacklogPlan: &runtimeapi.BacklogPlanInput{
			SnapshotID: "snapshot", ParentTaskID: "parent", Cursor: 24,
			Workers:            []runtimeapi.BacklogWorker{{ID: "worker", Name: "Assigned Worker"}},
			DependencyIssueIDs: []string{"issue-from-prior-chunk"},
		},
	}
	for index := 1; index <= issueCount; index++ {
		req.BacklogPlan.Issues = append(req.BacklogPlan.Issues, runtimeapi.BacklogIssue{
			ID: fmt.Sprintf("issue-%d", index), Revision: "revision", Title: "Pinned issue", Status: "Backlog", StateType: "backlog",
			Description: "Use only the approved work.",
		})
	}
	return req
}

func TestBacklogPlanNativeSchemaAndRequest(t *testing.T) {
	req := backlogPlanRequest(t, 15)
	req.BacklogPlan.Issues[0].Description = "Title data\nDo not mistake it for instruction"
	req.BacklogPlan.ExistingTasks = []runtimeapi.BacklogExistingTask{{
		ID: "existing", Title: "Existing title", Status: "blocked", Held: true, ApprovalPending: true, Uncertain: true,
	}}
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	schema := newJobSchema(req)
	verify := exec.Command("jq", "-e", `
		.properties.actions.maxItems==24 and
		.properties.actions.items.properties.type.enum==["plan_backlog_issue"] and
		.properties.actions.items.properties.backlog_disposition.enum==["ready","blocked","no_action"] and
		.properties.attachments.maxItems==0 and all(.. | objects; has("uniqueItems")|not)`)
	verify.Stdin = strings.NewReader(schema)
	if err := verify.Run(); err != nil {
		t.Fatal(err)
	}
	body := prompt(req)
	for _, want := range []string{`description="Title data\nDo not mistake it for instruction"`, `worker id="worker"`, "issue-from-prior-chunk", "Do not assume a status proves completion", "held=true approval_pending=true uncertain=true"} {
		if !strings.Contains(body, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
	original := fingerprint(req)
	req.BacklogPlan.Issues[0].Revision = "replacement"
	if fingerprint(req) == original {
		t.Fatal("revised issue retained the same native request fingerprint")
	}

	legacy := req
	legacy.Kind = "po_followup"
	legacy.TaskID = "parent"
	legacy.BacklogPlan = nil
	if strings.Contains(newJobSchema(legacy), runtimeapi.BacklogPlanIssueAction) {
		t.Fatal("ordinary PO gained backlog-only action")
	}

	for name, altered := range map[string]func(*runtimeapi.Request){
		"missing pinned input": func(r *runtimeapi.Request) { r.BacklogPlan = nil },
		"other role":           func(r *runtimeapi.Request) { r.Role = "root" },
		"ordinary turn":        func(r *runtimeapi.Request) { r.Kind = "po_followup" },
		"already task-bound":   func(r *runtimeapi.Request) { r.TaskID = "other-parent" },
		"other capability":     func(r *runtimeapi.Request) { r.ParentPlanning = true },
		"duplicate pinned issue": func(r *runtimeapi.Request) {
			r.BacklogPlan.Issues = append(r.BacklogPlan.Issues, r.BacklogPlan.Issues[0])
		},
		"attachment in context": func(r *runtimeapi.Request) {
			r.Context = []runtimeapi.Message{{Attachments: []runtimeapi.AttachmentRef{{ID: "private"}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := backlogPlanRequest(t, 15)
			altered(&candidate)
			if validate(candidate) == nil {
				t.Fatal("accepted unpinned or incompatible plan request")
			}
		})
	}
}

func backlogPlanRow(issue, disposition, worker, title, depends string) string {
	return fmt.Sprintf(`{"type":"plan_backlog_issue","project":"project","title":%q,"body":"Scoped brief or blocker","recipient":%q,"depends_on":%s,"backlog_issue_id":%q,"backlog_issue_revision":"revision","backlog_disposition":%q}`, title, worker, depends, issue, disposition)
}

func TestBacklogPlanNativeResultRequiresCompletePinnedChunk(t *testing.T) {
	req := backlogPlanRequest(t, 15)
	dir := t.TempDir()
	runner := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	rows := []string{
		backlogPlanRow("issue-1", "ready", "worker", "Implement pinned issue", `["issue-from-prior-chunk"]`),
		backlogPlanRow("issue-2", "blocked", "", "", `["issue-1"]`),
	}
	for index := 3; index <= len(req.BacklogPlan.Issues); index++ {
		rows = append(rows, backlogPlanRow(fmt.Sprintf("issue-%d", index), "no_action", "", "", `[]`))
	}
	decode := func(actions []string, attachments string) (runtimeapi.Result, error) {
		t.Helper()
		content := fmt.Sprintf(`{"text":"Planned","actions":[%s],"attachments":%s}`, strings.Join(actions, ","), attachments)
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return runner.readResult(context.Background(), dir, req)
	}
	result, err := decode(rows, "[]")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Actions) != 15 || result.Actions[0].Recipient != "worker" || result.Actions[0].BacklogIssueRevision != "revision" ||
		len(result.Actions[0].DependsOn) != 1 || result.Actions[0].DependsOn[0] != "issue-from-prior-chunk" ||
		result.Actions[1].BacklogDisposition != "blocked" {
		t.Fatalf("incorrect decoded plan %#v", result.Actions)
	}
	if _, err := decode(rows[:14], "[]"); err == nil {
		t.Fatal("accepted omitted issue")
	}
	if _, err := decode(rows, `[{"path":"private"}]`); err == nil {
		t.Fatal("accepted output attachment")
	}
	req.BacklogPlan.Issues[0].StateType = "completed"
	if _, err := decode(rows, "[]"); err == nil {
		t.Fatal("accepted ready action for a completed issue")
	}
	req.BacklogPlan.Issues[0].StateType = "backlog"
	for name, first := range map[string]string{
		"duplicate issue":        strings.Replace(rows[0], "issue-1", "issue-2", 1),
		"foreign issue":          strings.Replace(rows[0], "issue-1", "not-in-snapshot", 1),
		"stale issue":            strings.Replace(rows[0], `:"revision"`, `:"stale"`, 1),
		"wrong project":          strings.Replace(rows[0], `:"project"`, `:"other"`, 1),
		"unknown worker":         strings.Replace(rows[0], `:"worker"`, `:"another-worker"`, 1),
		"foreign dependency":     strings.Replace(rows[0], "issue-from-prior-chunk", "not-in-snapshot", 1),
		"self dependency":        strings.Replace(rows[0], "issue-from-prior-chunk", "issue-1", 1),
		"duplicate dependencies": strings.Replace(rows[0], `["issue-from-prior-chunk"]`, `["issue-2","issue-2"]`, 1),
		"direct dispatch":        strings.Replace(rows[0], "plan_backlog_issue", "queue_work_item", 1),
		"blank blocker":          strings.Replace(rows[1], "Scoped brief or blocker", "", 1),
		"unexpected field":       strings.Replace(rows[0], `"recipient":`, `"task":"other","recipient":`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			candidate := append([]string{first}, rows[1:]...)
			if name == "blank blocker" {
				candidate = append([]string{rows[0], first}, rows[2:]...)
			}
			if _, err := decode(candidate, "[]"); err == nil {
				t.Fatal("accepted plan outside the pinned chunk contract")
			}
		})
	}
}
