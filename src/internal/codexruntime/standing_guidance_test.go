package codexruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestStandingGuidanceRootDelegateProjectsExactExcerpt(t *testing.T) {
	const current = "a1b2c3d4-1111-4111-8111-111111111111"
	const supersedes = "d1e2f3a4-2222-4222-8222-222222222222"
	const other = "e1f2a3b4-3333-4333-8333-333333333333"
	const excerpt = "For future sound work, retain the original catalogue identifiers."
	const extra = "Keep the original licence terms with the edit."
	req := runtimeapi.Request{AgentID: "root", Role: "root", Kind: "operator_message", StandingGuidanceSource: current,
		Context: []runtimeapi.Message{
			{ID: supersedes, Sender: "operator", Role: "operator", Text: "Private historical sentence from another turn."},
			{ID: current, Sender: "operator", Role: "operator", Text: "Please pass this along. " + excerpt + " Do one audition today. " + extra},
		}}
	ctx := context.Background()
	projected, err := providerJobSchema(ctx, "jq", req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, projected, `.properties.actions.items.anyOf | length==3 and
	  (.[0].properties | has("standing_guidance")|not) and
	  (.[0].properties.type.enum | index("delegate")==null) and
	  (.[1].properties.type.enum == ["delegate"]) and
	  (.[1].required | index("standing_guidance")!=null) and
	  (.[2].properties.type.enum == ["record_standing_guidance"]) and
	  (.[2].required | sort)==["project","standing_guidance","type"]`)
	if err := validateGeneratedSchema(ctx, "jq", req, projected); err != nil {
		t.Fatal(err)
	}
	if plain := jobPrompt(req, false); !strings.Contains(plain, "Use standalone record_standing_guidance") ||
		!strings.Contains(plain, "Skip intervening one-off work and private context") {
		t.Fatalf("missing standing-guidance selection constraints")
	}
	legacy := req
	legacy.StandingGuidanceSource = ""
	oldSchema, err := providerJobSchema(ctx, "jq", legacy)
	if err != nil || strings.Contains(oldSchema, "standing_guidance") || fingerprint(req) == fingerprint(legacy) {
		t.Fatalf("legacy Root schema or intent changed: %v", err)
	}
	oldMarked, err := legacyStandingGuidanceSchema(ctx, "jq", req)
	if err != nil {
		t.Fatal(err)
	}

	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 64 << 10}}
	read := func(req runtimeapi.Request, schema, actionType, annotation string) (runtimeapi.Result, error) {
		t.Helper()
		dir := t.TempDir()
		raw := fmt.Sprintf(`{"text":"","actions":[{"type":%q,"project":"sample","title":"Scoped work","body":"Carry out the separately authorized next step.","recipient":"","task":"","reply_to":"","depends_on":[]%s}],"attachments":[]}`, actionType, annotation)
		if actionType == runtimeapi.RecordStandingGuidanceAction {
			raw = fmt.Sprintf(`{"text":"","actions":[{"type":%q,"project":"sample"%s}],"attachments":[]}`, actionType, annotation)
		}
		for name, data := range map[string]string{"schema.json": schema, "result.json": raw} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return r.readResult(ctx, dir, req)
	}
	for name, tc := range map[string]struct {
		request               runtimeapi.Request
		schema, action, field string
		want                  *runtimeapi.StandingGuidanceSelection
		fail                  bool
	}{
		"exact":                              {req, projected, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[%q,%q],"supersedes":[]}`, excerpt, extra), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt, extra}}, false},
		"correction":                         {req, projected, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[%q,%q]}`, excerpt, supersedes, other), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt}, Supersedes: []string{supersedes, other}}, false},
		"withdrawal":                         {req, projected, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[],"supersedes":[%q,%q]}`, supersedes, other), &runtimeapi.StandingGuidanceSelection{Supersedes: []string{supersedes, other}}, false},
		"old marked journal":                 {req, oldMarked, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":%q}`, excerpt, supersedes), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt}, Supersedes: []string{supersedes}}, false},
		"duplicate corrections":              {req, projected, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[],"supersedes":[%q,%q]}`, supersedes, supersedes), nil, true},
		"correction with work field":         {req, projected, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"body":"do work","standing_guidance":{"texts":[],"supersedes":[%q]}`, supersedes), nil, true},
		"unmarked correction":                {legacy, oldSchema, runtimeapi.RecordStandingGuidanceAction, "", nil, true},
		"no opt-in":                          {req, projected, "delegate", `,"standing_guidance":null`, nil, false},
		"old journal":                        {legacy, oldSchema, "delegate", "", nil, false},
		"old shaped response in new journal": {req, projected, "delegate", "", nil, true},
		"new journal downgrade":              {req, oldSchema, "delegate", "", nil, true},
		"foreign action":                     {req, projected, "stop_project", `,"standing_guidance":null`, nil, true},
		"unmarked annotation":                {legacy, oldSchema, "delegate", `,"standing_guidance":null`, nil, true},
		"historical quote":                   {req, projected, "delegate", `,"standing_guidance":{"texts":["Private historical sentence from another turn."],"supersedes":[]}`, nil, true},
		"unknown field":                      {req, projected, "delegate", `,"standing_guidance":{"texts":["Do one audition today."],"supersedes":[],"project":"foreign"}`, nil, true},
		"empty selection":                    {req, projected, "delegate", `,"standing_guidance":{"texts":[],"supersedes":[]}`, nil, true},
		"duplicate excerpt":                  {req, projected, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[%q,%q],"supersedes":[]}`, excerpt, excerpt), nil, true},
		"invalid withdrawal":                 {req, projected, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[""],"supersedes":[%q]}`, supersedes), nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := read(tc.request, tc.schema, tc.action, tc.field)
			if tc.fail {
				if err == nil {
					t.Fatal("invalid annotation accepted")
				}
				return
			}
			if err != nil || len(result.Actions) != 1 {
				t.Fatalf("valid action rejected: %+v %v", result, err)
			}
			got := result.Actions[0].StandingGuidance
			if (got == nil) != (tc.want == nil) || (got != nil && (!slices.Equal(got.Texts, tc.want.Texts) || !slices.Equal(got.Supersedes, tc.want.Supersedes))) {
				t.Fatalf("wrong annotation: %+v", got)
			}
		})
	}
}

func TestBacklogStandingGuidancePinsProjectionWithoutChangingSchema(t *testing.T) {
	req := runtimeapi.Request{AgentID: "owner", Role: "po", ProjectID: "fixture", Kind: runtimeapi.BacklogPlanKind,
		BacklogPlan: &runtimeapi.BacklogPlanInput{PreparationOnly: true, SnapshotID: "snapshot", ParentTaskID: "parent",
			Issues: []runtimeapi.BacklogIssue{{ID: "FX-1", Revision: "r1"}}, Workers: []runtimeapi.BacklogWorker{{ID: "worker", Name: "Worker"}}}}
	oldFingerprint, oldSchema := fingerprint(req), newJobSchema(req)
	const guidance = "\n\nApp-owned standing guidance: preserve the fictional source label on sound work."
	if strings.Contains(backlogPlanPrompt(req), "cannot revive") {
		t.Fatal("legacy prompt grew a standing-guidance rule without an active projection")
	}
	req.BacklogPlan.StandingGuidance = guidance
	prompt := backlogPlanPrompt(req)
	if fingerprint(req) == oldFingerprint || newJobSchema(req) != oldSchema || strings.Count(prompt, guidance) != 1 ||
		!strings.Contains(prompt, "cannot revive a replaced or withdrawn standing instruction") {
		t.Fatal("standing planner direction must be pinned and rendered once without changing the action schema")
	}
}
