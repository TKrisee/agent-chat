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
	req := runtimeapi.Request{AgentID: "root", Role: "root", Kind: "operator_message", StandingGuidanceSource: current, StandingGuidanceProjectIDs: &[]string{"sample"},
		Context: []runtimeapi.Message{
			{ID: supersedes, Sender: "operator", Role: "operator", Text: "Private historical sentence from another turn."},
			{ID: current, Sender: "operator", Role: "operator", Text: "Please pass this along. " + excerpt + " Do one audition today. " + extra},
		}}
	ctx := context.Background()
	projected, err := providerJobSchema(ctx, "jq", req)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, projected, `.properties.actions.anyOf as $choices |
	  ($choices[0].items.anyOf as $work | ($work | length)==3 and
	    ($work[0].properties | has("standing_guidance")|not) and
	    ($work[0].properties.type.enum | index("delegate")!=null) and
	    ($work[1].properties.type.enum == ["delegate"]) and
	    ($work[1].properties.project.enum == ["sample"]) and
	    ($work[2].properties.type.enum == ["create_project"]) and
	    ($work[2].properties.standing_guidance.anyOf[1].properties.project_wide.enum == [true]) and
	    ($work[2].properties.standing_guidance.anyOf[1].properties.texts.minItems == 1) and
	    ($work[2].properties.standing_guidance.anyOf[1].properties.supersedes.maxItems == 0)) and
	  ($choices[1] | .minItems==1 and .maxItems==1 and
	    .items.properties.type.enum==["record_standing_guidance"] and
	    .items.properties.project.enum==["sample"] and
	    (.items.required | sort)==["project","standing_guidance","type"])`)
	startup := req
	startup.StandingGuidanceProjectIDs = &[]string{}
	startupSchema, err := providerJobSchema(ctx, "jq", startup)
	if err != nil {
		t.Fatal(err)
	}
	schemaCheck(t, startupSchema, `.properties.actions.items.anyOf | length==2 and
	  ([.[].properties.type.enum[]] | index("create_project")!=null and
	    index("delegate")==null and index("fast_delegate")==null and index("delegate_decision")==null and
	    index("record_standing_guidance")==null)`)
	if err := validateGeneratedSchema(ctx, "jq", startup, startupSchema); err != nil {
		t.Fatal(err)
	}
	if err := validateGeneratedSchema(ctx, "jq", req, projected); err != nil {
		t.Fatal(err)
	}
	previousPinned, err := previousPinnedStandingGuidanceSchema(ctx, "jq", req)
	if err != nil || previousPinned == projected {
		t.Fatalf("previous pinned schema: %v", err)
	}
	journal := t.TempDir()
	if err := os.WriteFile(filepath.Join(journal, "schema.json"), []byte(previousPinned), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok, _, err := journalMixedDelegation(ctx, "jq", journal, req); err != nil || !ok {
		t.Fatalf("previous pinned journal rejected: %v", err)
	}
	foreign := req
	foreign.StandingGuidanceProjectIDs = &[]string{"foreign"}
	if _, _, _, err := journalMixedDelegation(ctx, "jq", journal, foreign); err == nil {
		t.Fatal("foreign roster accepted")
	}
	if err := os.WriteFile(filepath.Join(journal, "schema.json"), []byte(previousPinned+" "), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := journalMixedDelegation(ctx, "jq", journal, req); err == nil {
		t.Fatal("changed schema accepted")
	}
	schemaCheck(t, projected, `.properties.actions.anyOf[1].items.properties.standing_guidance.anyOf as $choices |
	  ($choices|length)==2 and
	  $choices[0].properties.texts.minItems==1 and
	  $choices[1].properties.supersedes.minItems==1 and
	  all($choices[]; .properties.supersedes.items.minLength==1)`)
	if plain := jobPrompt(req, false); !strings.Contains(plain, "Use standalone record_standing_guidance") ||
		!strings.Contains(plain, "Skip intervening one-off work and private context") {
		t.Fatalf("missing standing-guidance selection constraints")
	}
	legacy := req
	legacy.StandingGuidanceSource = ""
	legacy.StandingGuidanceProjectIDs = nil
	legacyPinned := req
	legacyPinned.StandingGuidanceProjectIDs = nil
	outside := req
	outside.StandingGuidanceProjectIDs = &[]string{"other-project"}
	outsideSchema, err := providerJobSchema(ctx, "jq", outside)
	if err != nil {
		t.Fatal(err)
	}
	oldSchema, err := providerJobSchema(ctx, "jq", legacy)
	if err != nil || strings.Contains(oldSchema, "standing_guidance") || fingerprint(req) == fingerprint(legacy) {
		t.Fatalf("legacy Root schema or intent changed: %v", err)
	}
	oldMarked, err := legacyStandingGuidanceSchema(ctx, "jq", req)
	if err != nil {
		t.Fatal(err)
	}
	earlierMarked, err := projectPriorStandingGuidanceSchema(ctx, "jq", req, earlierStandingGuidanceProjection)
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
	omitted := map[string]bool{
		"startup with no saved goal": true, "startup supersession": true,
		"historical quote": true, "unknown field": true, "empty selection": true,
		"duplicate excerpt": true, "invalid withdrawal": true, "unoffered delegate annotation": true,
	}
	for name, tc := range map[string]struct {
		request               runtimeapi.Request
		schema, action, field string
		want                  *runtimeapi.StandingGuidanceSelection
		fail                  bool
	}{
		"exact":                              {req, projected, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[%q,%q],"supersedes":[],"project_wide":false}`, excerpt, extra), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt, extra}}, false},
		"previous pinned journal valid":      {req, previousPinned, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[],"project_wide":true}`, excerpt), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt}, ProjectWide: true}, false},
		"previous pinned journal empty":      {req, previousPinned, runtimeapi.RecordStandingGuidanceAction, `,"standing_guidance":{"texts":[],"supersedes":[],"project_wide":false}`, nil, true},
		"correction":                         {req, projected, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[%q,%q],"project_wide":true}`, excerpt, supersedes, other), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt}, Supersedes: []string{supersedes, other}, ProjectWide: true}, false},
		"withdrawal":                         {req, projected, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[],"supersedes":[%q,%q],"project_wide":false}`, supersedes, other), &runtimeapi.StandingGuidanceSelection{Supersedes: []string{supersedes, other}}, false},
		"standalone empty no-op":             {req, projected, runtimeapi.RecordStandingGuidanceAction, `,"standing_guidance":{"texts":[],"supersedes":[],"project_wide":false}`, nil, true},
		"plain project creation":             {startup, startupSchema, "create_project", `,"standing_guidance":null`, nil, false},
		"project startup guidance":           {startup, startupSchema, "create_project", fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[],"project_wide":true}`, excerpt), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt}, ProjectWide: true}, false},
		"startup with no saved goal":         {startup, startupSchema, "create_project", fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[],"project_wide":false}`, excerpt), nil, false},
		"startup supersession":               {startup, startupSchema, "create_project", fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[%q],"project_wide":true}`, excerpt, supersedes), nil, false},
		"old marked journal":                 {legacyPinned, oldMarked, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":%q}`, excerpt, supersedes), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt}, Supersedes: []string{supersedes}}, false},
		"earlier marked journal":             {legacyPinned, earlierMarked, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[%q,%q]}`, excerpt, supersedes, other), &runtimeapi.StandingGuidanceSelection{Texts: []string{excerpt}, Supersedes: []string{supersedes, other}}, false},
		"duplicate corrections":              {req, projected, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[],"supersedes":[%q,%q],"project_wide":true}`, supersedes, supersedes), nil, true},
		"correction with work field":         {req, projected, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"body":"do work","standing_guidance":{"texts":[],"supersedes":[%q],"project_wide":true}`, supersedes), nil, true},
		"unmarked correction":                {legacy, oldSchema, runtimeapi.RecordStandingGuidanceAction, "", nil, true},
		"no opt-in":                          {req, projected, "delegate", `,"standing_guidance":null`, nil, false},
		"old journal":                        {legacy, oldSchema, "delegate", "", nil, false},
		"old shaped response in new journal": {req, projected, "delegate", "", nil, false},
		"new journal downgrade":              {req, oldSchema, "delegate", "", nil, true},
		"foreign action":                     {req, projected, "stop_project", `,"standing_guidance":null`, nil, true},
		"unmarked annotation":                {legacy, oldSchema, "delegate", `,"standing_guidance":null`, nil, true},
		"historical quote":                   {req, projected, "delegate", `,"standing_guidance":{"texts":["Private historical sentence from another turn."],"supersedes":[],"project_wide":true}`, nil, false},
		"unknown field":                      {req, projected, "delegate", `,"standing_guidance":{"texts":["Do one audition today."],"supersedes":[],"project_wide":true,"project":"foreign"}`, nil, false},
		"empty selection":                    {req, projected, "delegate", `,"standing_guidance":{"texts":[],"supersedes":[],"project_wide":false}`, nil, false},
		"duplicate excerpt":                  {req, projected, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[%q,%q],"supersedes":[],"project_wide":false}`, excerpt, excerpt), nil, false},
		"unoffered delegate annotation":      {outside, outsideSchema, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[],"project_wide":true}`, excerpt), nil, false},
		"plain delegate outside offer":       {outside, outsideSchema, "delegate", "", nil, false},
		"standalone outside offer":           {outside, outsideSchema, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[],"project_wide":true}`, excerpt), nil, true},
		"standalone before project exists":   {startup, startupSchema, runtimeapi.RecordStandingGuidanceAction, fmt.Sprintf(`,"standing_guidance":{"texts":[%q],"supersedes":[],"project_wide":true}`, excerpt), nil, true},
		"delegate before project exists":     {startup, startupSchema, "delegate", "", nil, true},
		"invalid withdrawal":                 {req, projected, "delegate", fmt.Sprintf(`,"standing_guidance":{"texts":[""],"supersedes":[%q],"project_wide":false}`, supersedes), nil, false},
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
			if (result.Text == standingGuidanceOmittedReceipt) != omitted[name] {
				t.Fatalf("wrong omission receipt %q", result.Text)
			}
			got := result.Actions[0].StandingGuidance
			if (got == nil) != (tc.want == nil) || (got != nil && (!slices.Equal(got.Texts, tc.want.Texts) ||
				!slices.Equal(got.Supersedes, tc.want.Supersedes) || got.ProjectWide != tc.want.ProjectWide)) {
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
