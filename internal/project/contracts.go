package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

type checkSpec struct {
	Command string `json:"cmd"`
	Timeout int    `json:"timeout_s"`
}

func (c checkSpec) MarshalJSON() ([]byte, error) {
	if c.Command == "" && c.Timeout == 0 {
		return []byte("null"), nil
	}
	type plain checkSpec
	return json.Marshal(plain(c))
}

type requirement struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	CheckHint string `json:"check_hint"`
}

type milestone struct {
	Number       int      `json:"n"`
	Title        string   `json:"title"`
	Goal         string   `json:"goal,omitempty"`
	Requirements []string `json:"requirements"`
	TryIt        string   `json:"try_it,omitempty"`
}

type question struct {
	RequestHome bool    `json:"request_home_folder,omitempty"`
	Text        string  `json:"text"`
	Assumption  *string `json:"assumption"`
	Blocking    bool    `json:"blocking"`
}

type skillDraft struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Body        string `json:"body"`
}

type partSpec struct {
	Folder       string      `json:"folder,omitempty"`
	ID           string      `json:"id"`
	Title        string      `json:"title"`
	Goal         string      `json:"goal"`
	Requirements []string    `json:"requirements"`
	Dependencies []string    `json:"depends_on"`
	Prepare      *string     `json:"prepare"`
	Check        checkSpec   `json:"check"`
	Skills       []string    `json:"skills"`
	NewSkill     *skillDraft `json:"new_skill"`
	Model        *string     `json:"model"`
	Effort       *string     `json:"effort"`
	Narrow       bool        `json:"narrow"`
	Image        bool        `json:"image,omitempty"`
}

type planChanges struct {
	Keep   []string `json:"keep"`
	Cancel []string `json:"cancel"`
	Add    []string `json:"add"`
}

type planWorkspace struct {
	Folders []store.WarmFolder `json:"folders"`
}

type plan struct {
	CheckFolder        string         `json:"check_folder,omitempty"`
	Workspace          *planWorkspace `json:"workspace,omitempty"`
	MergedCheckSkipped bool           `json:"-"`
	Revision           int            `json:"revision"`
	BasedOn            *int           `json:"based_on_revision"`
	Milestone          milestone      `json:"milestone"`
	Parts              []partSpec     `json:"parts"`
	Changes            planChanges    `json:"changes"`
	Check              checkSpec      `json:"milestone_check"`
}

func (p *plan) UnmarshalJSON(data []byte) error {
	type plain plan
	var wire struct {
		*plain
		MilestoneCheck json.RawMessage `json:"milestone_check"`
	}
	wire.plain = (*plain)(p)
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	p.Check = checkSpec{}
	p.MergedCheckSkipped = string(wire.MilestoneCheck) == "null"
	if len(wire.MilestoneCheck) != 0 && !p.MergedCheckSkipped {
		return json.Unmarshal(wire.MilestoneCheck, &p.Check)
	}
	return nil
}

func (p plan) MarshalJSON() ([]byte, error) {
	type plain plan
	var check json.RawMessage
	if p.MergedCheckSkipped {
		check = json.RawMessage("null")
	} else if p.Check != (checkSpec{}) {
		var err error
		check, err = json.Marshal(p.Check)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(struct {
		plain
		MilestoneCheck json.RawMessage `json:"milestone_check,omitempty"`
	}{plain(p), check})
}

type imageRequest struct {
	Prompt string `json:"prompt"`
}

func validImageRequest(image *imageRequest) bool {
	return image != nil && strings.TrimSpace(image.Prompt) != "" && len(image.Prompt) <= 4000
}

type intake struct {
	Image                *imageRequest `json:"image,omitempty"`
	Route                string        `json:"route"`
	ProjectID            *string       `json:"project_id"`
	ForwardText          *string       `json:"forward_text"`
	Name                 *string       `json:"name"`
	Folder               *string       `json:"folder"`
	AllowCheckedDelivery bool          `json:"allow_checked_delivery"`
	UseDefaultFolder     bool          `json:"use_default_folder"`
	RestatedGoal         string        `json:"restated_goal"`
	Brief                *string       `json:"brief_md"`
	Requirements         []requirement `json:"requirements"`
	Assumptions          []string      `json:"assumptions"`
	Questions            []question    `json:"questions"`
	Milestones           []milestone   `json:"milestones"`
	Plan                 *plan         `json:"plan"`
}

type review struct {
	Milestone int               `json:"milestone"`
	Revision  int               `json:"revision"`
	Verdict   string            `json:"verdict"`
	Summary   string            `json:"summary_md"`
	Launch    *store.LaunchSpec `json:"launch"`
}

type reply struct {
	To          *string  `json:"to_message_id"`
	Text        string   `json:"text"`
	Attachments []string `json:"attachment_ids"`
}

type leadTurn struct {
	Image       *imageRequest `json:"image,omitempty"`
	Replies     []reply       `json:"replies"`
	Questions   []question    `json:"questions"`
	Assumptions []string      `json:"assumptions_changed"`
	Review      *review       `json:"review"`
	Plan        *plan         `json:"plan"`
	Done        bool          `json:"done"`
}

type blocker struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

type workerReport struct {
	Attachments []workerAttachment `json:"attachments"`
	Status      string             `json:"status"`
	Summary     string             `json:"summary"`
	Prepare     *string            `json:"prepare"`
	Blocker     *blocker           `json:"blocker"`
}

var partID = regexp.MustCompile(`^p-[a-z0-9-]{2,40}$`)

func validateIntake(in intake, existing map[string]bool) error {
	if in.AllowCheckedDelivery && (in.Route != "new" || absent(in.Folder) || len(in.Questions) != 0 ||
		len(in.Milestones) != 1 || in.Plan == nil || len(in.Plan.Parts) != 1 || !in.Plan.Parts[0].Narrow ||
		in.Plan.Parts[0].Prepare != nil || len(in.Plan.Parts[0].Dependencies) != 0) {
		return fmt.Errorf("allow_checked_delivery requires a named new project with one narrow part, no preparation, dependencies, or questions")
	}
	if in.UseDefaultFolder && (in.Route != "new" || in.Folder != nil) {
		return fmt.Errorf("default folder is only for a new project with no named folder")
	}
	if err := validateQuestions(in.Questions); err != nil {
		return err
	}
	if in.Route == "image" {
		if !validImageRequest(in.Image) || in.Plan != nil || len(in.Questions) != 0 || in.Folder != nil ||
			in.ProjectID != nil || len(in.Milestones) != 0 || len(in.Requirements) != 0 {
			return errors.New("an attachment-only image needs an image description and no project work")
		}
		return nil
	}
	if in.Image != nil {
		return errors.New("image is only for the attachment-only route")
	}
	switch in.Route {
	case "existing":
		if in.ProjectID == nil || !existing[*in.ProjectID] || absent(in.ForwardText) || in.Plan != nil {
			return fmt.Errorf("existing route requires a known project and forward_text, with no new plan")
		}
		return nil
	case "new":
		if absent(in.Name) || absent(in.Brief) || in.Plan == nil || len(in.Requirements) == 0 || len(in.Milestones) == 0 {
			return fmt.Errorf("new project requires a name, brief, requirements, milestones and a first plan")
		}
	default:
		return fmt.Errorf("unknown route %q", in.Route)
	}
	known := make(map[string]bool)
	for _, item := range in.Requirements {
		if item.ID == "" || strings.TrimSpace(item.Text) == "" || known[item.ID] {
			return fmt.Errorf("empty or duplicate requirement %q", item.ID)
		}
		known[item.ID] = true
	}
	covered := make(map[string]bool)
	for i, item := range in.Milestones {
		if item.Number != i+1 || strings.TrimSpace(item.Title) == "" || len(item.Requirements) == 0 {
			return fmt.Errorf("milestones must have ordered numbers, titles and requirements")
		}
		for _, id := range item.Requirements {
			if !known[id] {
				return fmt.Errorf("unknown milestone requirement %s", id)
			}
			covered[id] = true
		}
	}
	for id := range known {
		if !covered[id] {
			return fmt.Errorf("no milestone covers requirement %s", id)
		}
	}
	return validatePlan(*in.Plan, nil, in.Milestones[0])
}

func absent(value *string) bool {
	return value == nil || strings.TrimSpace(*value) == ""
}

func validatePlan(next plan, previous *plan, expected milestone) error {
	if next.Workspace != nil {
		if err := validateWarmFolders(next.Workspace.Folders); err != nil {
			return err
		}
	}

	if next.Milestone.Number != expected.Number || strings.TrimSpace(next.Milestone.Title) == "" ||
		strings.TrimSpace(next.Milestone.TryIt) == "" || !sameSet(next.Milestone.Requirements, expected.Requirements) {
		return fmt.Errorf("milestone number and requirement IDs must match the accepted roadmap; include try_it")
	}
	if previous == nil {
		if next.Revision != 1 || next.BasedOn != nil {
			return fmt.Errorf("first revision must be 1 with null based_on_revision")
		}
	} else if next.BasedOn == nil || *next.BasedOn != previous.Revision || next.Revision != previous.Revision+1 {
		return fmt.Errorf("new plan must advance revision %d by one", previous.Revision)
	}
	if next.MergedCheckSkipped && next.Check != (checkSpec{}) {
		return fmt.Errorf("milestone check choice conflicts with command")
	}
	if next.Check == (checkSpec{}) && !next.MergedCheckSkipped {
		return fmt.Errorf("milestone check choice is missing")
	}
	if next.Check != (checkSpec{}) {
		if err := validateCheck(next.Check); err != nil {
			return fmt.Errorf("milestone check: %w", err)
		}
	}
	if err := validatePartFields(next.Parts); err != nil {
		return err
	}
	byID := make(map[string]partSpec)
	covered := make(map[string]bool)
	for _, part := range next.Parts {

		if err := validateCheck(part.Check); err != nil {
			return fmt.Errorf("part %s: %w", part.ID, err)
		}
		if err := validateRecipe(part.Prepare); err != nil {
			return fmt.Errorf("part %s: %w", part.ID, err)
		}
		if part.Model != nil {
			provider, name := modelChoice(*part.Model)
			if provider == "" || strings.TrimSpace(name) == "" {
				return fmt.Errorf("part %s needs a provider-qualified model or null", part.ID)
			}
		}
		for _, id := range part.Requirements {
			if !slices.Contains(expected.Requirements, id) {
				return fmt.Errorf("part %s covers unknown requirement %s", part.ID, id)
			}
			covered[id] = true
		}
		byID[part.ID] = part
	}
	for _, id := range expected.Requirements {
		if !covered[id] {
			return fmt.Errorf("uncovered requirement %s", id)
		}
	}
	pending := make(map[string]bool)
	for id := range byID {
		pending[id] = true
	}
	for len(pending) > 0 {
		before := len(pending)
		for id := range pending {
			ready := true
			for _, dep := range byID[id].Dependencies {
				if byID[dep].ID == "" {
					return fmt.Errorf("part %s depends on unknown part %s", id, dep)
				}
				ready = ready && !pending[dep]
			}
			if ready {
				delete(pending, id)
			}
		}
		if len(pending) == before {
			return fmt.Errorf("part dependencies contain a cycle")
		}
	}
	return validateChanges(next, previous)
}

func validatePartFields(parts []partSpec) error {
	seen := map[string]int{}
	var issues []string
	for i, part := range parts {
		path := fmt.Sprintf("plan.parts[%d]", i)
		if !partID.MatchString(part.ID) {
			issues = append(issues, fmt.Sprintf("%s.id: %q must start with p- and use 2–40 lowercase letters, digits or hyphens after it", path, part.ID))
		} else if earlier, ok := seen[part.ID]; ok {
			issues = append(issues, fmt.Sprintf("%s.id: %q duplicates plan.parts[%d].id", path, part.ID, earlier))
		} else {
			seen[part.ID] = i
		}
		if strings.TrimSpace(part.Title) == "" {
			issues = append(issues, fmt.Sprintf("%s.title: part %q needs a nonblank title", path, part.ID))
		}
		if strings.TrimSpace(part.Goal) == "" {
			issues = append(issues, fmt.Sprintf("%s.goal: part %q needs a nonblank goal", path, part.ID))
		}
		if err := validatePartSkills(part); err != nil {
			issues = append(issues, path+".skills: "+err.Error())
		}
		if len(part.Requirements) == 0 {
			issues = append(issues, fmt.Sprintf("%s.requirements: part %q needs at least one accepted milestone requirement ID, including supporting work", path, part.ID))
		}
	}
	if len(issues) > 0 {
		return fmt.Errorf("%s", strings.Join(issues, "\n"))
	}
	return nil
}

func validateChanges(next plan, before *plan) error {
	old := make(map[string]partSpec)
	if before != nil && next.Milestone.Number == before.Milestone.Number {
		for _, part := range before.Parts {
			old[part.ID] = part
		}
	}
	current := make(map[string]partSpec)
	for _, part := range next.Parts {
		current[part.ID] = part
	}
	seen := make(map[string]string)
	for _, id := range next.Changes.Keep {
		if old[id].ID == "" || current[id].ID == "" || seen[id] != "" || !reflect.DeepEqual(old[id], current[id]) {
			return fmt.Errorf("invalid kept part %q", id)
		}
		seen[id] = "keep"
	}
	for _, id := range next.Changes.Cancel {
		if old[id].ID == "" || seen[id] != "" {
			return fmt.Errorf("invalid cancelled part %q", id)
		}
		seen[id] = "cancel"
	}
	for _, id := range next.Changes.Add {
		if current[id].ID == "" || seen[id] == "add" || seen[id] == "keep" || (old[id].ID != "" && seen[id] != "cancel") {
			return fmt.Errorf("invalid added part %q", id)
		}
		seen[id] = "add"
	}
	for id := range old {
		if seen[id] == "" || (seen[id] == "cancel" && current[id].ID != "") {
			return fmt.Errorf("revision does not account for old part %q", id)
		}
	}
	for id := range current {
		if seen[id] != "keep" && seen[id] != "add" {
			return fmt.Errorf("revision does not account for current part %q", id)
		}
		if seen[id] == "keep" {
			for _, dep := range current[id].Dependencies {
				if seen[dep] != "keep" {
					return fmt.Errorf("part %s cannot be kept after dependency %s changes", id, dep)
				}
			}
		}
	}
	return nil
}

const checkSourceFile = `(?:"[^"\r\n]+\.(?:js|mjs|cjs|jsx|ts|tsx|html|css|go|py|rb|java|rs|php)"|'[^'\r\n]+\.(?:js|mjs|cjs|jsx|ts|tsx|html|css|go|py|rb|java|rs|php)'|[^\s;&|"'<>]+\.(?:js|mjs|cjs|jsx|ts|tsx|html|css|go|py|rb|java|rs|php))`

var (
	sourceGrep         = regexp.MustCompile(`(^|[;&])\s*(?:/usr/bin/)?grep(?:\s+[^;&|]*?)?\s+` + checkSourceFile + `\s*(?:[;&|]|$)`)
	sourceGrepPipeline = regexp.MustCompile(`(^|[;&])\s*(?:/bin/)?cat\s+(?:--\s+)?` + checkSourceFile + `\s*\|\s*(?:/usr/bin/)?grep(?:\s|$)`)
	fileExistenceOnly  = regexp.MustCompile(`^(?:test\s+-f\s+(?:"[^"]+"|'[^']+'|[^\s;&|]+)|\[\s+-f\s+(?:"[^"]+"|'[^']+'|[^\s;&|]+)\s+\])\s*;?$`)
)

func superficialCheck(command string) bool {
	command = strings.TrimSpace(command)
	return sourceGrep.MatchString(command) || sourceGrepPipeline.MatchString(command) || fileExistenceOnly.MatchString(command)
}

func validateCheck(check checkSpec) error {
	command := strings.TrimSpace(check.Command)
	if superficialCheck(command) {
		return fmt.Errorf("check must execute and assert behavior instead of only matching source code or checking that a file exists")
	}
	if command == "" || strings.ContainsRune(command, 0) || check.Timeout < 10 || check.Timeout > 3600 ||
		command == "true" || strings.HasPrefix(command, "echo ") {
		return fmt.Errorf("check must be a verifiable command with a 10–3600 second timeout")
	}
	return nil
}

func validateRecipe(recipe *string) error {
	if recipe == nil || *recipe == "npm-ci" || *recipe == "npm-install" || *recipe == "go-mod-download" {
		return nil
	}
	return fmt.Errorf("preparation recipe %q is unavailable in this slice", *recipe)
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right) && len(slices.Compact(left)) == len(a)
}

func validateReport(report workerReport) error {
	if strings.TrimSpace(report.Summary) == "" {
		return fmt.Errorf("a worker summary is required")
	}
	if err := validateRecipe(report.Prepare); err != nil {
		return err
	}
	switch report.Status {
	case "done":
		if report.Blocker == nil {
			return nil
		}
	case "needs_prepare":
		if report.Prepare != nil && report.Blocker == nil {
			return nil
		}
	case "blocked":
		if report.Blocker != nil && strings.TrimSpace(report.Blocker.Detail) != "" {
			return nil
		}
	}
	return fmt.Errorf("worker status %q disagrees with prepare or blocker", report.Status)
}
