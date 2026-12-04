package codexruntime

import (
	"fmt"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestFreshIsolatedParentProgressCannotSelectTask(t *testing.T) {
	const project = "fixture"
	const task = "07fc2de7-43a3-455b-aa05-f48ab67e611b"
	req := runtimeapi.Request{
		Role: "po", AgentID: "owner", Kind: "assignment", ProjectID: project, TaskID: task,
		DirectRootParentAssignment: true, IsolatedDirectAssignment: true,
	}
	schemaCheck(t, newJobSchema(req), `[.properties.actions.items | recurse(.anyOf[]?) |
		select((.properties.type.enum // []) | index("report_progress") != null) |
		.properties.task] | length > 0 and all(.[]; . == null or .enum == [""] or .const == "")`)

	canonical := `{"text":"","actions":[{"type":"report_progress","body":"No authorized row is offered under the current fence."}],"attachments":[]}`
	got, err := readContractRaw(t, req, canonical)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].Project != project || got.Actions[0].Task != "" {
		t.Fatalf("canonical progress lost its implicit project or selected a task: %+v %v", got, err)
	}
	for _, reserved := range []string{task, "07fc2de7-43a3-455b-aa05-f48ab67e611c"} {
		raw := strings.Replace(canonical, `"type":"report_progress"`, fmt.Sprintf(`"type":"report_progress","task":%q`, reserved), 1)
		if got, err := readContractRaw(t, req, raw); err == nil || len(got.Actions) != 0 {
			t.Fatalf("reserved task in fresh progress was admitted: %+v %v", got, err)
		}
	}

	// The separate hold-decision scope still accepts its exact task.
	root := runtimeapi.Request{AgentID: "root", Role: "root", Kind: "task_blocked", ProjectID: project, TaskID: task}
	hold := fmt.Sprintf(`{"text":"","actions":[{"type":"resolve_hold","project":%q,"title":"","body":"The exact prerequisite is satisfied.","recipient":"","task":%q,"reply_to":"","depends_on":[]}],"attachments":[]}`, project, task)
	got, err = readContractRaw(t, root, hold)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].Task != task {
		t.Fatalf("exact hold resolution lost its authenticated task: %+v %v", got, err)
	}
}
