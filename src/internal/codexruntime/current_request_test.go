package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCurrentRootRequestMarkedPrompt(t *testing.T) {
	_, req, _ := setup(t)
	req.AgentID = "root"
	req.Role = "root"
	req.Kind = "operator_message"
	req.TaskID = ""
	req.StandingGuidanceSource = "9a7b6c5d-1111-4111-8111-111111111111"
	projects := []string{"project"}
	req.StandingGuidanceProjectIDs = &projects
	req.Context = []runtimeapi.Message{{ID: req.StandingGuidanceSource, Sender: "operator", Role: "operator", Text: "Make a fictional welcome note."}, {ID: "9a7b6c5d-2222-4222-8222-222222222222", Sender: "operator", Role: "operator", Text: "Historical unrelated note."}}
	req.Instructions = "Preserve unrelated instructions.\n\nEvent: operator_message\nMake a fictional welcome note."
	old := fingerprint(req)
	oldSchema, err := providerJobSchema(t.Context(), "jq", req)
	if err != nil {
		t.Fatal(err)
	}
	req.CurrentRootRequestSource = req.StandingGuidanceSource
	if fingerprint(req) == old {
		t.Fatal("marked intent not pinned")
	}
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	markedSchema, err := providerJobSchema(t.Context(), "jq", req)
	if err != nil || markedSchema == oldSchema {
		t.Fatalf("marked schema missing: %v", err)
	}
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "schema.json"), []byte(markedSchema), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok, _, err := journalMixedDelegation(t.Context(), "jq", dir, req); err != nil || !ok {
		t.Fatalf("marked retry rejected: %v", err)
	}
	if err = os.WriteFile(filepath.Join(dir, "schema.json"), []byte(oldSchema), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := journalMixedDelegation(t.Context(), "jq", dir, req); err == nil {
		t.Fatal("marked request accepted pre-marker journal")
	}
	unmarked := req
	unmarked.CurrentRootRequestSource = ""
	if _, ok, _, err := journalMixedDelegation(t.Context(), "jq", dir, unmarked); err != nil || !ok {
		t.Fatalf("old unmarked journal rejected: %v", err)
	}
	prompt := jobPrompt(req, false)
	if strings.Count(prompt, "Make a fictional welcome note.") != 1 || !strings.Contains(prompt, "CURRENT OPERATOR REQUEST TO ADDRESS NOW") || !strings.Contains(prompt, "Historical unrelated note.") || !strings.Contains(prompt, "Preserve unrelated instructions.") {
		t.Fatal("current/historical prompt separation failed")
	}
	req.CurrentRootRequestSource = "9a7b6c5d-3333-4333-8333-333333333333"
	if validate(req) == nil {
		t.Fatal("unbound source accepted")
	}
}

func TestOrdinaryDispositionMapping(t *testing.T) {
	r, req, _ := setup(t)
	req.AgentID = "root"
	req.Role = "root"
	req.Kind = "operator_message"
	req.TaskID = ""
	req.StandingGuidanceSource = "9a7b6c5d-1111-4111-8111-111111111111"
	req.CurrentRootRequestSource = req.StandingGuidanceSource
	projects := []string{"project"}
	req.StandingGuidanceProjectIDs = &projects
	req.Context = []runtimeapi.Message{{ID: req.StandingGuidanceSource, Sender: "operator", Role: "operator", Text: "Use original recordings for future sound work."}}
	schema, err := providerJobSchema(t.Context(), "jq", req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, schema, `.properties | has("guidance_edit") and (.actions.anyOf|not)`)
	if err = validateGeneratedSchema(t.Context(), "jq", req, schema); err != nil {
		t.Fatal(err)
	}
	edit := `{"type":"record_standing_guidance","project":"project","standing_guidance":{"texts":["Use original recordings for future sound work."],"supersedes":[],"project_wide":true}}`
	action := `{"type":"delegate","project":"project","title":"Draft note","body":"Draft and return a note.","recipient":"","task":"","reply_to":"","depends_on":[],"standing_guidance":null}`
	stop := `{"type":"stop_project","project":"project","title":"","body":"","recipient":"","task":"","reply_to":"","depends_on":[]}`
	create := `{"type":"create_project","project":"new-project","title":"New project","body":"Draft a note.","recipient":"","task":"","reply_to":"","depends_on":[],"standing_guidance":null}`
	for name, tc := range map[string]struct {
		actions, edit string
		ok            bool
		typ           string
	}{
		"status":                              {`[]`, `null`, true, ""},
		"instruction":                         {`[]`, edit, true, "record_standing_guidance"},
		"withdrawal":                          {`[]`, `{"type":"record_standing_guidance","project":"project","standing_guidance":{"texts":[],"supersedes":["9a7b6c5d-3333-4333-8333-333333333333"],"project_wide":false}}`, true, "record_standing_guidance"},
		"work":                                {`[` + action + `]`, `null`, true, "delegate"},
		"mixed":                               {`[` + action + `]`, edit, true, "delegate"},
		"stop with stray edit":                {`[` + stop + `]`, edit, true, "stop_project"},
		"new project with other edit":         {`[` + create + `]`, edit, true, "create_project"},
		"optional stop cannot become primary": {`[]`, stop, false, ""},
		"malformed optional preserves work":   {`[` + action + `]`, stop, true, "delegate"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			raw := `{"text":"A result","actions":` + tc.actions + `,"attachments":[],"guidance_edit":` + tc.edit + `}`
			if e := os.WriteFile(filepath.Join(dir, "schema.json"), []byte(schema), 0600); e != nil {
				t.Fatal(e)
			}
			if e := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); e != nil {
				t.Fatal(e)
			}
			got, e := r.readResult(t.Context(), dir, req)
			if (e == nil) != tc.ok {
				t.Fatalf("result=%+v err=%v", got, e)
			}
			if tc.typ != "" && (len(got.Actions) != 1 || got.Actions[0].Type != tc.typ) {
				t.Fatalf("wrong disposition %+v", got.Actions)
			}
			if name == "stop with stray edit" || name == "new project with other edit" || name == "malformed optional preserves work" {
				if !strings.Contains(got.Text, "optional standing guidance edit was not saved") || got.Actions[0].StandingGuidance != nil {
					t.Fatalf("omission not visible or edit retained: %+v", got)
				}
			}
		})
	}
	for name, textField := range map[string]string{"absent": "", "null": `,"text":null`} {
		t.Run(name+" primary text rejected", func(t *testing.T) {
			dir := t.TempDir()
			raw := `{"actions":[` + stop + `],"attachments":[],"guidance_edit":` + edit + textField + `}`
			if err := os.WriteFile(filepath.Join(dir, "schema.json"), []byte(schema), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := r.readResult(t.Context(), dir, req); err == nil {
				t.Fatal("malformed primary text accepted")
			}
		})
	}
}
