package runtimeapi

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// TurnActionContract is the executable action offer for one authorized turn.
// Its fields drive the model schema, agent instructions, and action admission.
// Ordinary workflow turns still use their existing contracts.
type TurnActionContract struct {
	project      string
	text         string
	maxText      int
	requiresText bool
	emptyText    bool
	action       actionDefinition
	maxActions   int
}

type actionDefinition struct {
	name        string
	description string
	fields      []actionField
}

type actionField struct {
	name        string
	description string
	schema      map[string]any
	// Copy validates and transfers an offered field. Comparing with the original
	// afterward prevents unoffered fields from slipping through normalization.
	copy func(dst *Action, source Action) bool
}

// NativeActionContract projects only app-pinned facts. A recognized mode with
// missing or inconsistent authority gets a text-only offer, never a broader
// fallback. Durable authorization is checked again by the service on apply.
func NativeActionContract(req Request) (TurnActionContract, bool) {
	contract := TurnActionContract{project: req.ProjectID}
	switch {
	case req.Kind == FencedPODirectReceiptKind || req.FencedPODirectReceipt:
		contract.text, contract.maxText, contract.requiresText = "Address the original sender privately. Confirm receipt and distinguish what remains pending from work already done.", 4096, true
		if !FencedPODirectReceiptValid(req) || len(req.FencedPODirectReceiptTasks) == 0 {
			return contract, true
		}
		tasks := make([]string, 0, len(req.FencedPODirectReceiptTasks))
		for _, task := range req.FencedPODirectReceiptTasks {
			tasks = append(tasks, task.ID)
		}
		contract.maxActions = 1
		contract.action = actionDefinition{name: FencedPODirectReceiptLinkAction, description: "Link the original private message to one explicitly identified relevant task. This starts no work.", fields: []actionField{
			actionIDField("task", "Exact offered task to associate with this private receipt.", tasks, func(a Action) string { return a.Task }, func(a *Action, v string) { a.Task = v }),
		}}
		if len(req.FencedPODirectReceiptIssues) > 0 {
			issues := make([]string, 1, len(req.FencedPODirectReceiptIssues)+1)
			for _, issue := range req.FencedPODirectReceiptIssues {
				issues = append(issues, issue.ID)
			}
			contract.action.fields = append(contract.action.fields,
				actionIDField("issue", "Optional exact saved issue for these private notes. Use empty when none applies.", issues, func(a Action) string { return a.BacklogIssueID }, func(a *Action, v string) { a.BacklogIssueID = v }))
		}
		return contract, true
	case req.BacklogMilestonePublication:
		contract.text = "Summarize the exact accepted milestone for the operator and distinguish any remaining work. Leave actions and attachments empty. The app forwards the original files already linked to this report."
		contract.requiresText = true
		return contract, true
	case req.RetainedCheckoutWork:
		contract.text = "Return one factual text receipt. Describe checks run, exits and blockers. For each actual deliverable in the approved checkout, give its relative path and SHA-256 if verified. Do not upload files or return any action."
		contract.requiresText = true
		return contract, true
	case IsAcceptedReportFeedback(req.Kind):
		contract.text, contract.requiresText = "Privately explain what this exact accepted report or answer establishes.", true
		if req.Kind != AcceptedReportFeedbackKind || req.Role != "po" || req.ProjectID == "" || req.TaskID != "" || len(req.Context) == 0 {
			return contract, true
		}
		var refs []string
		for _, ref := range req.Context[0].Attachments {
			refs = append(refs, ref.ID)
		}
		refs = offerIDs(refs)
		if req.ActionOffersPinned {
			refs = slices.DeleteFunc(refs, func(id string) bool { return !slices.Contains(req.ActionReferenceIDs, id) })
		}
		if len(refs) == 0 {
			return contract, true
		}
		contract.maxActions = 1
		contract.action = actionDefinition{name: RequestProductChoiceAction, description: "Ask one informational question about this accepted report when the recorded answer does not already settle it.", fields: []actionField{
			actionTextField("title", "Operator-facing question title.", 160, true, func(a Action) string { return a.Title }, func(a *Action, v string) { a.Title = v }),
			actionTextField("body", "Explain the question and how the offered files relate to its options.", 8192, false, func(a Action) string { return a.Body }, func(a *Action, v string) { a.Body = v }),
			productChoiceField(),
			actionIDsField("reference_ids", "Select the exact original attachments for this question.", refs, 1, 32, func(a Action) []string { return a.ReferenceIDs }, func(a *Action, v []string) { a.ReferenceIDs = v }),
		}}
		return contract, true
	case req.LocalCandidateIntake:
		contract.text = "Record only what is needed to coordinate the supplied local assignment."
		if req.Role == "root" && req.Kind == "operator_message" && req.ProjectID != "" && req.TaskID == "" {
			contract.maxActions = 1
			contract.action = actionDefinition{name: "delegate", description: "Send one bounded assignment to the existing project owner.", fields: []actionField{
				actionTextField("title", "Title of the assignment in the supplied scope.", 250, false, func(a Action) string { return a.Title }, func(a *Action, v string) { a.Title = v }),
			}}
		}
		return contract, true
	case req.IsolatedOperatorIntake:
		return isolatedIntakeContract(req), true
	case req.IsolatedDirectAssignment && req.Role == "po" && req.Kind == "assignment" &&
		req.ProjectID != "" && req.TaskID != "" && len(req.IsolatedReadyActions) == 0:
		contract.text = "Explain which concrete prerequisite prevented independent planning."
		contract.maxActions = 1
		contract.action = actionDefinition{name: "report_progress", description: "Report the missing prerequisite to Root without assigning work.", fields: []actionField{
			actionTextField("body", "Identify the specific missing evidence, dependency or input.", 4096, false, func(a Action) string { return a.Body }, func(a *Action, v string) { a.Body = v }),
		}}
		return contract, true
	case IsPlanRowDecisionJob(req.Kind):
		if req.Role != "po" || req.ProjectID == "" || req.TaskID == "" {
			return contract, true
		}
		if req.Kind == PlanRowAnswerKind {
			contract.text, contract.maxText = "Explain how the recorded answer applies to the exact saved work row.", 4096
			if req.PlanRowAnswerAuthorized {
				contract.maxActions = 1
				contract.action = actionDefinition{name: "queue_work_item", description: "Admit the exact approved saved work row. The app supplies the worker and the saved brief."}
			}
			return contract, true
		}
		contract.text, contract.emptyText = "Leave text empty. Put any question in the action.", true
		contract.maxActions = 1
		contract.action = actionDefinition{name: "request_approval", description: "Ask one operator decision about the exact saved work row.", fields: []actionField{
			actionTextField("title", "Short operator-facing decision title.", 250, false, func(a Action) string { return a.Title }, func(a *Action, v string) { a.Title = v }),
			actionTextField("body", "Explain the exact decision needed to continue this row.", 4096, false, func(a Action) string { return a.Body }, func(a *Action, v string) { a.Body = v }),
		}}
		return contract, true
	case req.Kind == ReceiptEvidenceReplyKind || req.Kind == RootProductChoiceAnswerKind || req.Kind == ProjectReportDecisionAssessmentKind || req.Kind == LocalHoldAnswerAssessmentKind:
		contract.text, contract.requiresText = "Return a factual text acknowledgment of the exact recorded decision.", true
		return contract, true
	}
	return TurnActionContract{}, false
}

func isolatedIntakeContract(req Request) TurnActionContract {
	contract := TurnActionContract{
		project: req.ProjectID, maxText: 4096,
		text: "Explain any offered work you skipped and why.",
	}
	if req.Role != "po" || req.Kind != "assignment" || !req.IsolatedDirectAssignment || req.ProjectID == "" || req.TaskID == "" || len(req.Context) <= 3 {
		return contract
	}
	var workers []string
	for _, worker := range req.Context[3:] {
		if worker.Sender == "service" && worker.Role == "system" {
			workers = append(workers, worker.ID)
		}
	}
	workers = offerIDs(workers)
	if len(workers) == 0 {
		return contract
	}
	batch := len(req.LocalCandidateIssueKeys) != 0
	contract.maxActions = 1
	contract.action = actionDefinition{name: "queue_work_item", description: "Assign supplied work to a registered worker. The app supplies the approved title and brief.", fields: []actionField{
		actionIDField("recipient", "Choose an offered worker by exact ID.", workers, func(a Action) string { return a.Recipient }, func(a *Action, v string) { a.Recipient = v }),
	}}
	if batch {
		keys := offerIDs(req.LocalCandidateIssueKeys)
		if req.ActionOffersPinned {
			keys = slices.DeleteFunc(keys, func(key string) bool { return !slices.Contains(req.ActionPlanKeys, key) })
		}
		if len(keys) == 0 || len(keys) > LocalCandidateRowLimit {
			contract.maxActions = 0
			return contract
		}
		contract.maxActions = len(keys)
		contract.action.fields = append(contract.action.fields,
			actionIDField("plan_key", "Choose one offered work row by its exact key.", keys, func(a Action) string { return a.PlanKey }, func(a *Action, v string) { a.PlanKey = v }),
			actionIDsField("depends_on", "Use earlier selected row keys for genuine prerequisites. Use an empty list when there are none.", keys, 0, LocalCandidateRowLimit, func(a Action) []string { return a.DependsOn }, func(a *Action, v []string) { a.DependsOn = v }),
		)
	}
	if len(req.LocalCandidateReportIDs) != 0 {
		refs := offerIDs(req.ActionReferenceIDs)
		if !req.ActionOffersPinned || len(refs) != 0 {
			minimum := 0
			if !batch {
				minimum = 1
			}
			contract.action.fields = append(contract.action.fields, actionIDsField("reference_ids", "Select only eligible original files relevant to this worker.", refs, minimum, 32, func(a Action) []string { return a.ReferenceIDs }, func(a *Action, v []string) { a.ReferenceIDs = v }))
		} else if !batch {
			contract.maxActions = 0
		}
	}
	return contract
}

// Guidance describes only what this turn can return. Context-derived fields
// are omitted from the model schema and restored before durable validation.
func (c TurnActionContract) Guidance() string {
	var text strings.Builder
	text.WriteString(c.text)
	if c.maxActions == 0 {
		text.WriteString(" Return no actions or attachments.")
		return text.String()
	}
	text.WriteString("\n\nAvailable action: " + c.action.name + ". " + c.action.description)
	if c.maxActions == 1 {
		text.WriteString(" Return at most one action.")
	} else {
		text.WriteString(" Select each row at most once and return prerequisites first.")
	}
	text.WriteString(" The app fills the current project. Return no attachments.")
	for _, field := range c.action.fields {
		text.WriteString("\n- " + field.name + ": " + field.description)
	}
	return text.String()
}

// ActionTypes lists the action names actually offered by this contract.
func (c TurnActionContract) ActionTypes() []string {
	if c.maxActions == 0 {
		return nil
	}
	return []string{c.action.name}
}

// OutputSchema uses a closed shape: the model sees the choices it must make,
// without blank placeholders for inapplicable or service-derived fields.
func (c TurnActionContract) OutputSchema() string {
	action := contractObject(nil, map[string]any{})
	if c.maxActions != 0 {
		fields := map[string]any{"type": map[string]any{"type": "string", "enum": []string{c.action.name}, "description": c.action.description}}
		required := []string{"type"}
		for _, field := range c.action.fields {
			fields[field.name] = field.schema
			required = append(required, field.name)
		}
		action = contractObject(required, fields)
	}
	text := map[string]any{"type": "string", "description": c.text}
	if c.requiresText {
		text["minLength"] = 1
	}
	if c.emptyText {
		text["maxLength"] = 0
	}
	if c.maxText > 0 {
		text["maxLength"] = c.maxText
	}
	schema := contractObject([]string{"text", "actions", "attachments"}, map[string]any{
		"text": text, "actions": map[string]any{"type": "array", "maxItems": c.maxActions, "items": action},
		"attachments": map[string]any{"type": "array", "maxItems": 0, "items": contractObject(nil, map[string]any{})},
	})
	// The schema consists entirely of primitive JSON data supplied by the catalog.
	encoded, _ := json.Marshal(schema)
	return string(encoded)
}

func contractObject(required []string, properties map[string]any) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": properties}
}

// Normalize applies only the known project default. It accepts a matching
// explicit project from an earlier client, but rejects a different one.
func (c TurnActionContract) Normalize(a Action) (Action, bool) {
	if c.maxActions == 0 || a.Type != c.action.name || (a.Project != "" && a.Project != c.project) {
		return Action{}, false
	}
	a.Project = c.project
	if len(a.DependsOn) == 0 {
		a.DependsOn = nil
	}
	if len(a.ReferenceIDs) == 0 {
		a.ReferenceIDs = nil
	}
	normalized := Action{Type: a.Type, Project: c.project}
	for _, field := range c.action.fields {
		if !field.copy(&normalized, a) {
			return Action{}, false
		}
	}
	if !reflect.DeepEqual(a, normalized) {
		return Action{}, false
	}
	return normalized, true
}

// ValidateResult checks turn-wide limits and order after checking each action.
func (c TurnActionContract) ValidateResult(result Result) bool {
	if len(result.Attachments) != 0 || len(result.Actions) > c.maxActions || (c.requiresText && strings.TrimSpace(result.Text) == "") ||
		(c.maxText > 0 && len(result.Text) > c.maxText) || (c.emptyText && strings.TrimSpace(result.Text) != "") {
		return false
	}
	emitted := map[string]bool{}
	for _, a := range result.Actions {
		normalized, ok := c.Normalize(a)
		if !ok {
			return false
		}
		if normalized.PlanKey == "" {
			continue
		}
		if emitted[normalized.PlanKey] {
			return false
		}
		for _, key := range normalized.DependsOn {
			if !emitted[key] {
				return false
			}
		}
		emitted[normalized.PlanKey] = true
	}
	return true
}

func offerIDs(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if id != "" && !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	return out
}

func actionIDField(name, description string, allowed []string, get func(Action) string, set func(*Action, string)) actionField {
	return actionField{name, description, map[string]any{"type": "string", "enum": allowed, "description": description}, func(dst *Action, source Action) bool {
		value := get(source)
		if !slices.Contains(allowed, value) {
			return false
		}
		set(dst, value)
		return true
	}}
}

func actionIDsField(name, description string, allowed []string, min, max int, get func(Action) []string, set func(*Action, []string)) actionField {
	item := map[string]any{"type": "string"}
	if len(allowed) != 0 {
		item["enum"] = allowed
	}
	return actionField{name, description, map[string]any{"type": "array", "description": description, "items": item, "minItems": min, "maxItems": max}, func(dst *Action, source Action) bool {
		values := get(source)
		if len(values) < min || len(values) > max {
			return false
		}
		seen := map[string]bool{}
		for _, id := range values {
			if id == "" || seen[id] || (len(allowed) != 0 && !slices.Contains(allowed, id)) {
				return false
			}
			seen[id] = true
		}
		set(dst, values)
		return true
	}}
}

func actionTextField(name, description string, max int, oneLine bool, get func(Action) string, set func(*Action, string)) actionField {
	return actionField{name, description, map[string]any{"type": "string", "description": description, "minLength": 1, "maxLength": max}, func(dst *Action, source Action) bool {
		value := get(source)
		if strings.TrimSpace(value) == "" || len(value) > max || !utf8.ValidString(value) || strings.ContainsRune(value, 0) ||
			(oneLine && strings.ContainsAny(value, "\r\n")) {
			return false
		}
		set(dst, value)
		return true
	}}
}

var actionChoiceOptionID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$`)

func productChoiceField() actionField {
	const description = "Offer 2 to 12 distinct options. For single choice set both selection limits to 1. For multiple choice set max_selections to at least 2."
	option := contractObject([]string{"id", "label"}, map[string]any{
		"id":    map[string]any{"type": "string", "pattern": actionChoiceOptionID.String()},
		"label": map[string]any{"type": "string", "minLength": 1, "maxLength": 240},
	})
	schema := contractObject([]string{"mode", "options", "min_selections", "max_selections"}, map[string]any{
		"mode":           map[string]any{"type": "string", "enum": []string{"single", "multiple"}},
		"options":        map[string]any{"type": "array", "minItems": 2, "maxItems": 12, "items": option},
		"min_selections": map[string]any{"type": "integer", "minimum": 1, "maximum": 12},
		"max_selections": map[string]any{"type": "integer", "minimum": 1, "maximum": 12},
	})
	schema["description"] = description
	return actionField{"product_choice", description, schema, func(dst *Action, source Action) bool {
		if !ValidActionProductChoice(source.ProductChoice) {
			return false
		}
		dst.ProductChoice = source.ProductChoice
		return true
	}}
}

// ValidActionProductChoice validates a newly proposed choice. Selection
// results belong to a different turn and cannot be supplied by the proposer.
func ValidActionProductChoice(choice *ProductChoice) bool {
	if choice == nil || len(choice.Options) < 2 || len(choice.Options) > 12 || len(choice.SelectedIDs) != 0 ||
		choice.MinSelections < 1 || choice.MinSelections > choice.MaxSelections || choice.MaxSelections > len(choice.Options) {
		return false
	}
	switch choice.Mode {
	case "single":
		if choice.MinSelections != 1 || choice.MaxSelections != 1 {
			return false
		}
	case "multiple":
		if choice.MaxSelections < 2 {
			return false
		}
	default:
		return false
	}
	ids, labels := map[string]bool{}, map[string]bool{}
	for _, option := range choice.Options {
		label := option.Label
		folded := strings.ToLower(label)
		if !actionChoiceOptionID.MatchString(option.ID) || ids[option.ID] || label == "" || strings.TrimSpace(label) != label ||
			len(label) > 240 || !utf8.ValidString(label) || strings.ContainsAny(label, "\r\n\x00") || labels[folded] {
			return false
		}
		ids[option.ID], labels[folded] = true, true
	}
	return true
}
