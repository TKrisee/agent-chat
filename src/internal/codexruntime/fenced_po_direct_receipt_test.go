package codexruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestFencedPODirectReceiptNativePrivateAndExact(t *testing.T) {
	r, req, tmp := setup(t)
	req.AgentID, req.Role, req.Kind, req.TaskID = "fixture-owner", "po", runtimeapi.FencedPODirectReceiptKind, ""
	req.FencedPODirectReceipt = true
	req.Context = []runtimeapi.Message{{ID: "original-source", Sender: "operator", Role: "operator", Text: "Please associate catalogue token HARBOR-543 with the existing tidal review. Do not start work."}}
	req.FencedPODirectReceiptTasks = []runtimeapi.FencedPODirectReceiptTask{{ID: "task-exact", Title: "Tidal review"}}
	schema, err := providerJobSchema(t.Context(), r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, schema, `.properties | .attachments.maxItems==0 and .text.minLength==1 and
	  (.actions | .maxItems==1 and (.items.required|sort)==["task","type"] and
	    .items.properties.type.enum==["link_direct_receipt"] and .items.properties.task.enum==["task-exact"])`)
	baseline := req
	baseline.FencedPODirectReceiptTasks = nil
	plain, err := providerJobSchema(t.Context(), r.cfg.JQPath, baseline)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, plain, `.properties.actions.maxItems==0`)
	if fingerprint(baseline) == fingerprint(req) {
		t.Fatal("the native intent does not bind offered task selection")
	}
	const reply = `{"text":"I received the catalogue token. No work has started.","actions":[{"type":"link_direct_receipt","task":"task-exact"}],"attachments":[]}`
	t.Setenv("FAKE_RESULT", reply)
	t.Setenv("FAKE_ARGS", filepath.Join(tmp, "args"))

	result, err := r.Execute(t.Context(), req)
	if err != nil || len(result.Actions) != 1 || result.Actions[0].Project != req.ProjectID || result.Actions[0].Task != "task-exact" {
		t.Fatalf("private association was not normalized: %+v %v", result, err)
	}
	prompt, err := os.ReadFile(filepath.Join(tmp, "input"))
	if err != nil || !strings.Contains(string(prompt), "HARBOR-543") || !strings.Contains(string(prompt), "Tidal review") ||
		strings.Contains(string(prompt), "queue_work_item") {
		t.Fatalf("unexpected private mailbox input: %v", err)
	}
	args, err := os.ReadFile(filepath.Join(tmp, "args"))
	if err != nil {
		t.Fatal(err)
	}
	for _, cue := range []string{"--sandbox\nread-only", "--disable\nshell_tool", `web_search="disabled"`} {
		if !strings.Contains(string(args), cue) {
			t.Fatalf("missing private isolation %q", cue)
		}
	}
	for name, payload := range map[string]string{
		"unoffered task":    strings.Replace(reply, "task-exact", "task-foreign", 1),
		"worker action":     strings.Replace(reply, "link_direct_receipt", "queue_work_item", 1),
		"recipient":         strings.Replace(reply, `"task":"task-exact"`, `"task":"task-exact","recipient":"worker"`, 1),
		"no acknowledgment": strings.Replace(reply, "I received the catalogue token. No work has started.", " ", 1),
		"upload":            strings.Replace(reply, `"attachments":[]`, `"attachments":[{"path":"private.txt","name":"private.txt","media_type":"text/plain"}]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for name, data := range map[string]string{"schema.json": schema, "result.json": payload} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.readResult(t.Context(), dir, req); err == nil {
				t.Fatal("invalid private receipt result permitted")
			}
		})
	}
	req.Context[0].Sender = "worker"
	if err := validate(req); err == nil {
		t.Fatal("a worker message was admitted to an operator-only mode")
	}
}

func TestFencedPODirectReceiptSelectsOnlyOfferedSavedIssue(t *testing.T) {
	r, req, _ := setup(t)
	req.AgentID, req.Role, req.Kind, req.TaskID = "fixture-owner", "po", runtimeapi.FencedPODirectReceiptKind, ""
	req.FencedPODirectReceipt = true
	req.Context = []runtimeapi.Message{{ID: "original-source", Sender: "operator", Role: "operator", Text: "Keep private evidence on FX-47 with the Tidal review."}}
	req.FencedPODirectReceiptTasks = []runtimeapi.FencedPODirectReceiptTask{{ID: "task-exact", Title: "Tidal review"}}
	req.FencedPODirectReceiptIssues = []runtimeapi.FencedPODirectReceiptIssue{
		{ID: "FX-47", Title: "Review tidal candidates", Revision: "r1"},
		{ID: "FX-48", Title: "Archive tidal samples", Revision: "r2"},
	}
	schema, err := providerJobSchema(t.Context(), r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, schema, `.properties.actions.items |
	  (.required|sort)==["issue","task","type"] and
	  .properties.issue.enum==["","FX-47","FX-48"] and .properties.task.enum==["task-exact"]`)
	const reply = `{"text":"I received the private evidence.","actions":[{"type":"link_direct_receipt","task":"task-exact","issue":"FX-47"}],"attachments":[]}`
	t.Setenv("FAKE_RESULT", reply)
	result, err := r.Execute(t.Context(), req)
	if err != nil || len(result.Actions) != 1 || result.Actions[0].Project != req.ProjectID || result.Actions[0].Task != "task-exact" ||
		result.Actions[0].BacklogIssueID != "FX-47" || result.Actions[0].ExternalIssueID != "" {
		t.Fatalf("private association was not normalized: %+v %v", result, err)
	}
	for name, payload := range map[string]string{
		"unoffered issue":    strings.Replace(reply, "FX-47", "FX-50", 1),
		"free-form revision": strings.Replace(reply, `"issue":"FX-47"`, `"issue":"FX-47","revision":"r999"`, 1),
		"foreign project":    strings.Replace(reply, `"issue":"FX-47"`, `"issue":"FX-47","project":"foreign"`, 1),
		"no issue selected":  strings.Replace(reply, "FX-47", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for name, data := range map[string]string{"schema.json": schema, "result.json": payload} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := r.readResult(t.Context(), dir, req)
			if name == "no issue selected" {
				if err != nil || len(result.Actions) != 1 || result.Actions[0].BacklogIssueID != "" {
					t.Fatalf("task-only link lost: %+v %v", result, err)
				}
			} else if err == nil {
				t.Fatal("foreign saved issue scope accepted")
			}
		})
	}
}
