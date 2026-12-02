package codexruntime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestLocalHoldSupervisorContract(t *testing.T) {
	req := runtimeapi.Request{Role: "root", Kind: "task_blocked", ProjectID: "alpha", TaskID: "task", LocalHoldSupervisor: true}
	cmd := exec.Command("jq", "-e", `.properties.actions.maxItems == 1 and .properties.actions.items.properties.type.enum == ["delegate","investigate_hold"]`)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	if err := cmd.Run(); err != nil {
		t.Fatal("supervisor schema")
	}
	if !strings.Contains(prompt(req), "original local hold remains active") || !strings.Contains(prompt(req), "Do not repeat effects") {
		t.Fatal("supervisor guidance missing")
	}
	old := req
	old.LocalHoldSupervisor = false
	if fingerprint(old) == fingerprint(req) {
		t.Fatal("supervisor flag omitted from fingerprint")
	}
	cmd = exec.Command("jq", "-e", `(.properties.actions.items.properties.type.enum | index("resolve_hold")) != null`)
	cmd.Stdin = strings.NewReader(newJobSchema(old))
	if err := cmd.Run(); err != nil {
		t.Fatal("ordinary hold schema changed")
	}
}

func TestLocalHoldSupervisorDecisionUsesExactOfferedProgress(t *testing.T) {
	const offered = "ce35dc35-a98e-41de-92ec-d0b4d7146afb"
	const other = "d1f6b420-ea49-4be4-a6c0-ccd90c15c9b0"
	req := runtimeapi.Request{
		ID: "job", AgentID: "root", Role: "root", Kind: "task_blocked", ProjectID: "alpha", TaskID: "task", LocalHoldSupervisor: true,
		Workspace: t.TempDir(), Instructions: "Assess the current hold.",
		LocalHoldDecisionRefs: []string{offered},
		Context: []runtimeapi.Message{
			{ID: offered, Sender: "po", Role: "po", Text: "Ask for the narrowly scoped support export or confirmation that it is unavailable."},
			{ID: other, Sender: "po", Role: "po", Text: "Another progress update."},
		},
	}
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, newJobSchema(req), `.properties.actions.maxItems == 1 and (.properties.actions.items.properties.type.enum|sort) == ["delegate","investigate_hold","request_approval"]`)
	guide := prompt(req)
	for _, want := range []string{"one standalone request_approval", offered, "Keep the private hold reason and task title private"} {
		if !strings.Contains(guide, want) {
			t.Fatalf("supervisor guidance missing %q", want)
		}
	}
	const question = "Can support supply the scope-limited export or confirm it is unavailable?"
	approval := `{"type":"request_approval","project":"alpha","title":"Scoped support export","body":"` + question + `","recipient":"operator","task":"","reply_to":"` + offered + `","depends_on":[]}`
	output := func(actions string) string { return `{"text":"","actions":[` + actions + `],"attachments":[]}` }
	got, err := readRaw(t, req, output(approval))
	if err != nil || len(got.Actions) != 1 || got.Actions[0].ReplyTo != offered {
		t.Fatalf("offered approval did not preserve provenance: %+v %v", got.Actions, err)
	}

	withSummary := strings.Replace(output(approval), `"text":""`, `"text":"Separate disclosure"`, 1)
	got, err = readRaw(t, req, withSummary)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].ReplyTo != offered || got.Text != "" {
		t.Fatalf("standalone approval did not discard incidental summary: %+v %v", got, err)
	}
	maximum := strings.Repeat("é", 2048)
	if got, err = readRaw(t, req, output(strings.Replace(approval, question, maximum, 1))); err != nil || len(got.Actions) != 1 || got.Actions[0].Body != maximum {
		t.Fatalf("4096-byte approval body was rejected: %v", err)
	}
	note := filepath.Join(req.Workspace, "note.txt")
	if err := os.WriteFile(note, []byte("Unshared detail"), 0600); err != nil {
		t.Fatal(err)
	}
	withAttachment := strings.Replace(output(approval), `"attachments":[]`, `"attachments":[{"path":`+strconv.Quote(note)+`,"name":"note.txt","media_type":"text/plain"}]`, 1)
	for name, raw := range map[string]string{
		"attachment":          withAttachment,
		"unoffered context":   output(strings.Replace(approval, offered, other, 1)),
		"missing reference":   output(strings.Replace(approval, offered, "", 1)),
		"foreign project":     output(strings.Replace(approval, `"project":"alpha"`, `"project":"other"`, 1)),
		"other recipient":     output(strings.Replace(approval, `"recipient":"operator"`, `"recipient":"po"`, 1)),
		"task override":       output(strings.Replace(approval, `"task":""`, `"task":"task"`, 1)),
		"dependencies":        output(strings.Replace(approval, `"depends_on":[]`, `"depends_on":["other"]`, 1)),
		"mixed":               output(approval + "," + approval),
		"oversize UTF-8 body": output(strings.Replace(approval, question, maximum+"x", 1)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := readRaw(t, req, raw); err != errRoleAction {
				t.Fatalf("invalid decision: %v", err)
			}
		})
	}

	legacy := req
	legacy.LocalHoldDecisionRefs = nil
	if _, err := readRaw(t, legacy, output(approval)); err != errRoleAction {
		t.Fatalf("approval accepted without offer: %v", err)
	}
	empty := legacy
	empty.LocalHoldDecisionRefs = []string{}
	swapped := req
	swapped.LocalHoldDecisionRefs = []string{other}
	if fingerprint(legacy) != fingerprint(empty) || fingerprint(req) == fingerprint(legacy) || fingerprint(req) == fingerprint(swapped) {
		t.Fatal("offered references did not bind exactly without changing legacy identity")
	}
	for name, change := range map[string]func(*runtimeapi.Request){
		"outside supervisor": func(r *runtimeapi.Request) { r.LocalHoldSupervisor = false },
		"outside context":    func(r *runtimeapi.Request) { r.Context = nil },
		"duplicate offer":    func(r *runtimeapi.Request) { r.LocalHoldDecisionRefs = []string{offered, offered} },
		"group progress":     func(r *runtimeapi.Request) { r.Context[0].GroupRecipient = "group:alpha" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := req
			bad.Context = append([]runtimeapi.Message(nil), req.Context...)
			change(&bad)
			if validate(bad) == nil {
				t.Fatal("invalid progress offer was accepted")
			}
		})
	}
}
