package codexruntime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRootExistingTaskUsesOnlyExactConfirmedHandoff(t *testing.T) {
	r, req, _ := setup(t)
	req.AgentID, req.Kind, req.TaskID = "root", "operator_message", ""
	req.FastRouting = true
	const task = "9a7b6c5d-2222-4222-8222-222222222222"
	const origin = "9a7b6c5d-1111-4111-8111-111111111111"
	const enduring = "For all future work on this project, retain original source identifiers."
	req.Context = []runtimeapi.Message{{ID: origin, Sender: "operator", Role: "operator", Text: "Continue the approved example once. " + enduring}}
	req.RootExistingTask = &runtimeapi.RootExistingTaskOffer{TaskID: task, ProjectID: req.ProjectID, Title: "Existing handoff", Confirmed: true}
	req.StandingGuidanceSource = origin
	req.StandingGuidanceProjectIDs = &[]string{req.ProjectID}
	schema, err := providerJobSchema(t.Context(), r.cfg.JQPath, req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, schema, `.properties | .attachments.maxItems==0 and
	  (.actions.anyOf|length)==2 and
	  (.actions.anyOf[0].items.properties |
	    .type.enum==["fast_delegate"] and .project.enum==["project"] and
	    .task.enum==["9a7b6c5d-2222-4222-8222-222222222222"] and
	    .recipient.enum==[""] and has("standing_guidance"))`)
	plain := req
	plain.RootExistingTask = &runtimeapi.RootExistingTaskOffer{TaskID: task, ProjectID: req.ProjectID, Title: "Existing handoff"}
	plainSchema, err := providerJobSchema(t.Context(), r.cfg.JQPath, plain)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, plainSchema, `.properties.actions.anyOf |
	  any(.[]; .items.properties.type.enum==["record_standing_guidance"]) and
	  any(.[]; .items.properties.type.enum==["fast_delegate"])`)
	if err := validateGeneratedSchema(t.Context(), r.cfg.JQPath, req, schema); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []runtimeapi.Request{req, plain} {
		dir := t.TempDir()
		current, err := providerJobSchema(t.Context(), r.cfg.JQPath, candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "schema.json"), []byte(current), 0600); err != nil {
			t.Fatal(err)
		}
		if _, ok, _, err := journalMixedDelegation(t.Context(), r.cfg.JQPath, dir, candidate); err != nil || !ok {
			t.Fatalf("current task-offer schema rejected: %v", err)
		}
		old, err := previousPinnedStandingGuidanceSchema(t.Context(), r.cfg.JQPath, candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "schema.json"), []byte(old), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := journalMixedDelegation(t.Context(), r.cfg.JQPath, dir, candidate); err == nil {
			t.Fatal("old schema accepted for new task offer")
		}
	}
	if err := validateGeneratedSchema(t.Context(), r.cfg.JQPath, plain, plainSchema); err != nil {
		t.Fatal(err)
	}
	handoff := fmt.Sprintf(`{"type":"fast_delegate","project":"project","task":%q,"title":"","recipient":"","body":"Complete the approved one-time example.","standing_guidance":{"texts":[%q],"supersedes":[],"project_wide":true}}`, task, enduring)
	record := fmt.Sprintf(`{"type":"record_standing_guidance","project":"project","standing_guidance":{"texts":[%q],"supersedes":[],"project_wide":true}}`, enduring)
	wire := func(text, actions string) string {
		return `{"text":"` + text + `","actions":[` + actions + `],"attachments":[]}`
	}
	for name, tc := range map[string]struct {
		req         runtimeapi.Request
		schema, raw string
		want        bool
	}{
		"exact handoff and guidance":   {req, schema, wire("", handoff), true},
		"unoffered task":               {req, schema, wire("", strings.Replace(handoff, task, origin, 1)), false},
		"handoff plus separate action": {req, schema, wire("", handoff+","+record), false},
		"confirmed guidance only":      {req, schema, wire("", record), false},
		"confirmed empty":              {req, schema, wire("", ""), false},
		"confirmed blocker":            {req, schema, wire("The supplied context establishes a missing input.", ""), true},
		"unconfirmed guidance only":    {plain, plainSchema, wire("", record), true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for name, data := range map[string]string{"schema.json": tc.schema, "result.json": tc.raw} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := r.readResult(t.Context(), dir, tc.req)
			if (err == nil) != tc.want {
				t.Fatalf("unexpected result %+v: %v", result, err)
			}
			if name == "exact handoff and guidance" && (len(result.Actions) != 1 || result.Actions[0].Task != task ||
				result.Actions[0].StandingGuidance == nil || result.Actions[0].StandingGuidance.Texts[0] != enduring) {
				t.Fatalf("exact continuation lost its separate durable excerpt: %+v", result)
			}
		})
	}
}
