package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

type checkSpec struct {
	Command string `json:"cmd"`
	Timeout int    `json:"timeout_s"`
}

type requirement struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	CheckHint string `json:"check_hint"`
}

type milestone struct {
	Number       int      `json:"n"`
	Name         string   `json:"name,omitempty"`
	Title        string   `json:"title"`
	Goal         string   `json:"goal,omitempty"`
	Requirements []string `json:"requirements"`
	TryIt        string   `json:"try_it,omitempty"`
}

type question struct {
	Text       string            `json:"text"`
	Setup      []store.SetupStep `json:"setup"` // what the customer does to set up what the Lead needs
	Options    []choice          `json:"options"`
	Assumption *string           `json:"assumption"`
	Blocking   bool              `json:"blocking"`
	Parts      []string          `json:"parts"` // the parts that wait for the answer; none means everything waits
}

// choice is one thing the customer could mean: the word for it, and how to
// tell it apart.
type choice struct {
	Label  string `json:"label"`
	Detail string `json:"detail"`
}

// accessRequest is a setting or a program a part needs, with what it is for
// in the words the customer reads.
type accessRequest struct {
	Access  string `json:"access"`
	What    string `json:"what"`
	Program string `json:"program,omitempty"`
}

type partSpec struct {
	AccessNeeds    []accessRequest `json:"access_needs,omitempty"`
	Needs          []connectorNeed `json:"needs,omitempty"`
	Submodules     []string        `json:"submodules,omitempty"`
	ReadSubmodules []string        `json:"read_submodules,omitempty"`
	SeedFolders    []string        `json:"seed_folders,omitempty"`
	Folder         string          `json:"folder,omitempty"`
	ID             string          `json:"id"`
	Title          string          `json:"title"`
	Goal           string          `json:"goal"`
	Requirements   []string        `json:"requirements"`
	Dependencies   []string        `json:"depends_on"`
	Check          checkSpec       `json:"check"`
	Skills         []string        `json:"skills"`
	Model          *string         `json:"model"`
	Effort         *string         `json:"effort"`
	Narrow         bool            `json:"narrow"`
	Image          bool            `json:"image,omitempty"`
	waited         string          // for its worker: what it waited for and has now
}

type planChanges struct {
	Keep   []string `json:"keep"`
	Cancel []string `json:"cancel"`
}

type planWorkspace struct {
	Folders []store.WarmFolder `json:"folders"`
}

type plan struct {
	Workspace *planWorkspace `json:"workspace,omitempty"`
	Revision  int            `json:"revision"`
	BasedOn   *int           `json:"based_on_revision"`
	Milestone milestone      `json:"milestone"`
	Parts     []partSpec     `json:"parts"`
	Changes   planChanges    `json:"changes"`
}

type imageRequest struct {
	Prompt string `json:"prompt"`
}

func validImageRequest(image *imageRequest) bool {
	return image != nil && strings.TrimSpace(image.Prompt) != ""
}

// intake is where a Shop message goes. What a new project is and how it is
// built is the Lead's start card.
type intake struct {
	Route       string        `json:"route"`
	ProjectID   *string       `json:"project_id"`
	ForwardText *string       `json:"forward_text"`
	Name        *string       `json:"name"`
	Folders     []string      `json:"folders"`
	Question    *shopQuestion `json:"question"`
	Reply       *string       `json:"reply_md"`
	Image       *imageRequest `json:"image,omitempty"`
}

type shopQuestion struct {
	Text    string   `json:"text"`
	Options []choice `json:"options"`
}

// startProposal is the start card: what the customer reads, and what the app
// builds from once they press Start.
type startProposal struct {
	Understood   string        `json:"understood_md"`
	Existing     *string       `json:"existing_md"`
	Adding       *string       `json:"adding_md"`
	First        string        `json:"first_md"`
	Assuming     string        `json:"assuming_md"`
	Folder       *string       `json:"folder"`
	Brief        string        `json:"brief_md"`
	Requirements []requirement `json:"requirements"`
	Milestones   []milestone   `json:"milestones"`
}

type review struct {
	Milestone int               `json:"milestone"`
	Revision  int               `json:"revision"`
	Verdict   string            `json:"verdict"`
	Summary   string            `json:"summary_md"`
	Launch    *store.LaunchSpec `json:"launch"`
}

// reply is a chat message of the Lead, to the customer or to the agents it
// names, or an emoji on the message with that number.
type reply struct {
	To     []string `json:"to"`
	Text   string   `json:"text"`
	Detail string   `json:"detail"`
	On     int64    `json:"on"`
}

// roadmapChange is what a change of the project's goal does to its roadmap.
type roadmapChange struct {
	Requirements []requirement `json:"requirements"` // the new ones, and those that read differently now
	Milestones   []milestone   `json:"milestones"`   // every one that isn't delivered yet
}

type leadTurn struct {
	Replies     []reply        `json:"replies"`
	Questions   []question     `json:"questions"`
	Answered    []string       `json:"answered"` // the open questions the chat answered, by ID
	Rules       []string       `json:"rules_added"`
	Assumptions []string       `json:"assumptions_changed"`
	Dropped     []string       `json:"assumptions_dropped"` // rules and earlier notes that no longer hold, by ID
	Review      *review        `json:"review"`
	Plan        *plan          `json:"plan"`
	Roadmap     *roadmapChange `json:"roadmap,omitempty"`
	Done        bool           `json:"done"`
	GoOn        bool           `json:"go_on"` // the customer wants stopped or paused work to go on
	Start       *startProposal `json:"start,omitempty"`
	Waiting     []partWait     `json:"waiting"`
}

// partWait is a stopped part that goes on with another part or with the answer
// to an open question, whose ID on is.
type partWait struct {
	Part string `json:"part"`
	On   string `json:"on"`
}

type blocker struct {
	Detail string `json:"detail"`
	Access string `json:"access,omitempty"`
	What   string `json:"what,omitempty"`
}

type workerReport struct {
	Attachments []workerAttachment `json:"attachments"` // the pictures the app asked for
	runID       string             // Assigned by the app to the turn that returned this report.
	Status      string             `json:"status"`
	Summary     string             `json:"summary"`
	Message     *string            `json:"message"` // posted in the project chat
	Blocker     *blocker           `json:"blocker"`
}

var partID = regexp.MustCompile(`^p-[a-z0-9-]{2,40}$`)

// validateIntake checks only what the engine needs to act on the route.
func validateIntake(in intake, existing map[string]bool) error {
	switch in.Route {
	case "image":
		if !validImageRequest(in.Image) {
			return errors.New("an attachment-only image needs an image description")
		}
		return nil
	case "answer":
		if absent(in.Reply) {
			return errors.New("an answer needs reply_md")
		}
		return nil
	case "existing":
		if in.ProjectID == nil || !existing[*in.ProjectID] || absent(in.ForwardText) {
			return fmt.Errorf("existing route requires a known project and forward_text")
		}
		return nil
	case "new":
		if absent(in.Name) {
			return errors.New("a new project needs a name")
		}
		return nil
	case "ask":
		if in.Question == nil || strings.TrimSpace(in.Question.Text) == "" {
			return errors.New("asking needs a question")
		}
		return nil
	}
	return fmt.Errorf("unknown route %q", in.Route)
}

// validateStart checks a start card's roadmap and first plan, and that the
// customer has something to read in it.
func validateStart(start startProposal, first *plan) error {
	if strings.TrimSpace(start.Understood) == "" || strings.TrimSpace(start.First) == "" || strings.TrimSpace(start.Assuming) == "" {
		return errors.New("the start card needs understood_md, first_md and assuming_md")
	}
	if first == nil || len(start.Milestones) == 0 {
		return errors.New("the start card comes with its milestones and the plan for the first one")
	}
	if err := validateRoadmap(start.Requirements, start.Milestones); err != nil {
		return err
	}
	return validatePlan(*first, nil, start.Milestones[0])
}

func validateRoadmap(requirements []requirement, roadmap []milestone) error {
	for i, item := range roadmap {
		if item.Number != i+1 {
			return fmt.Errorf("milestone %d must have the number %d", item.Number, i+1)
		}
		for _, id := range item.Requirements {
			if !slices.ContainsFunc(requirements, func(known requirement) bool { return known.ID == id }) {
				return fmt.Errorf("unknown milestone requirement %s", id)
			}
		}
	}
	return nil
}

// noteID names an assumption by its text, so that the Lead can drop it while
// others come and go.
func noteID(text string) string { return "n" + safeID(text)[:8] }

// changedRoadmap is the project's requirements and milestones after change.
// The delivered milestones stay as they are.
func (s *projectState) changedRoadmap(change *roadmapChange) ([]requirement, []milestone) {
	if change == nil {
		return s.Requirements, s.Roadmap
	}
	requirements := slices.Clone(s.Requirements)
	for _, item := range change.Requirements {
		if i := slices.IndexFunc(requirements, func(old requirement) bool { return old.ID == item.ID }); i >= 0 {
			requirements[i] = item
		} else {
			requirements = append(requirements, item)
		}
	}
	delivered := s.Roadmap
	if !s.Done {
		delivered = s.Roadmap[:s.Plan.Milestone.Number-1]
	}
	return requirements, append(slices.Clone(delivered), change.Milestones...)
}

// validateRevision checks a Lead turn's plan for milestone number, on the
// roadmap as the turn leaves it.
func (s *projectState) validateRevision(out leadTurn, number int) error {
	requirements, roadmap := s.changedRoadmap(out.Roadmap)
	if out.Roadmap != nil {
		if err := validateRoadmap(requirements, roadmap); err != nil {
			return err
		}
	}
	if number > len(roadmap) {
		return fmt.Errorf("add milestone %d to the roadmap", number)
	}
	if out.Plan == nil {
		return errors.New("a changed roadmap comes with a plan revision; keep the parts that go on")
	}
	return validatePlan(*out.Plan, &s.Plan, roadmap[number-1])
}

func absent(value *string) bool {
	return value == nil || strings.TrimSpace(*value) == ""
}

// validatePlan checks what the engine needs to run a plan: the roadmap
// milestone it belongs to, the next revision, real and unique part ids,
// acyclic dependencies, known requirement ids, kept parts it can reuse, and
// check commands it can run. Coverage, wording and sizes are the Lead's call.
func validatePlan(next plan, previous *plan, expected milestone) error {
	if next.Workspace != nil {
		if err := validateWarmFolders(next.Workspace.Folders); err != nil {
			return err
		}
	}
	if next.Milestone.Number != expected.Number {
		return fmt.Errorf("plan must be for roadmap milestone %d", expected.Number)
	}
	if previous == nil {
		if next.Revision != 1 || next.BasedOn != nil {
			return fmt.Errorf("first revision must be 1 with null based_on_revision")
		}
	} else if next.BasedOn == nil || *next.BasedOn != previous.Revision || next.Revision != previous.Revision+1 {
		return fmt.Errorf("new plan must advance revision %d by one", previous.Revision)
	}
	byID := make(map[string]partSpec)
	for _, part := range next.Parts {
		if !partID.MatchString(part.ID) || byID[part.ID].ID != "" {
			return fmt.Errorf("part id %q must be unique and match p-[a-z0-9-]", part.ID)
		}
		if err := validateCheck(part.Check); err != nil {
			return fmt.Errorf("part %s: %w", part.ID, err)
		}
		for _, id := range part.Requirements {
			if !slices.Contains(expected.Requirements, id) {
				return fmt.Errorf("part %s covers unknown requirement %s", part.ID, id)
			}
		}
		byID[part.ID] = part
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

// validateChanges checks the two lists the engine acts on: a kept part's
// finished work is reused, so it must be unchanged; every other part of the
// previous revision must be cancelled, so its worker stops.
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
	for _, id := range next.Changes.Keep {
		if old[id].ID == "" || !samePart(old[id], current[id]) {
			return fmt.Errorf("kept part %q must be unchanged from the previous revision", id)
		}
	}
	for id := range old {
		if !slices.Contains(next.Changes.Keep, id) && !slices.Contains(next.Changes.Cancel, id) {
			return fmt.Errorf("previous part %q must be kept or cancelled", id)
		}
	}
	return nil
}

// part is the plan's part with this ID, or an empty one.
func (p plan) part(id string) partSpec {
	for _, part := range p.Parts {
		if part.ID == id {
			return part
		}
	}
	return partSpec{}
}

// fillKept adds the parts the Lead keeps and didn't write out again, each part
// in its old place. In a large milestone they are most of the plan, and no
// message reaches the Lead while it writes.
func (p *plan) fillKept(before plan) {
	if p.Milestone.Number != before.Milestone.Number {
		p.Changes = planChanges{} // a new milestone keeps nothing
		return
	}
	var parts []partSpec
	for _, part := range before.Parts {
		if i := slices.IndexFunc(p.Parts, func(own partSpec) bool { return own.ID == part.ID }); i >= 0 {
			parts, p.Parts = append(parts, p.Parts[i]), slices.Delete(slices.Clone(p.Parts), i, i+1)
		} else if slices.Contains(p.Changes.Keep, part.ID) {
			parts = append(parts, part)
		}
	}
	p.Parts = append(parts, p.Parts...)
}

// settleChanges starts a kept part again when a part it builds on does.
func (p *plan) settleChanges() {
	for i := 0; i < len(p.Changes.Keep); i++ {
		id := p.Changes.Keep[i]
		if slices.ContainsFunc(p.Parts, func(part partSpec) bool {
			return part.ID == id && slices.ContainsFunc(part.Dependencies, func(dep string) bool { return !slices.Contains(p.Changes.Keep, dep) })
		}) {
			p.Changes.Keep, p.Changes.Cancel = slices.Delete(p.Changes.Keep, i, i+1), append(p.Changes.Cancel, id)
			i = -1
		}
	}
}

// samePart compares parts as saved, so an empty list and a missing one match.
func samePart(a, b partSpec) bool {
	left, errA := json.Marshal(a)
	right, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(left) == string(right)
}

func validateCheck(check checkSpec) error {
	if strings.TrimSpace(check.Command) == "" {
		return fmt.Errorf("check needs a command")
	}
	return nil
}

// validateReport checks that the status carries what the engine acts on.
func validateReport(report workerReport) error {
	switch {
	case report.Status == "done" && report.Blocker == nil,
		report.Status == "blocked" && report.Blocker != nil:
		return nil
	}
	return fmt.Errorf("worker status %q disagrees with blocker", report.Status)
}
