package project

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/skills"
	"github.com/TKrisee/slop-machine/internal/store"
)

type turnScope struct {
	CompositeReadRoots         []string
	GitData                    []string // where Git keeps its data for the folder a worker writes in
	Cache                      string   // the project's package cache
	UseHomeFolder              bool
	AllowOutsideWorkerCommands bool
	ProjectID, AvoidProvider   string
	ReadRoots                  []string
	Picks                      []skills.Skill // to read and follow in this turn
	PicksOnly                  bool           // without the role's skills and the library
	ReplyOnly, Narrow          bool
	KeepSession                bool // for the next worker in the folder
	Image, AttachmentOnly      bool
	mcpDirectory               string
	// appTools are app-served MCP tools for this session.
	appTools []mcpproxy.Internal
}

var workerSkills = []string{"principle-prove-it-works", "principle-fix-root-causes", "principle-subtract-before-you-add", "report", "principle-test-behavior-not-implementation", "principle-attack-the-premise", "tdd", "web-pictures", "web-videos", "make-pictures"}

// roleSkills are the skills every turn of a role may need.
var roleSkills = map[string][]string{
	"intake":   {"in-your-own-words", "unslop"},
	"lead":     {"skill-writing", "principle-never-block-on-the-human", "principle-subtract-before-you-add", "principle-sequence-verifiable-units", "principle-prove-it-works", "milestones", "check-commands", "review", "milestone-messages", "eta", "approved", "make-pictures", "in-your-own-words", "sharpen", "reframe", "unslop", "principle-experience-first", "principle-test-behavior-not-implementation", "principle-attack-the-premise", "bro", "ketchup", "principle-separate-before-serializing-shared-state"},
	"worker":   workerSkills,
	"narrow":   workerSkills,
	"tester":   {"web-pictures"},
	"reviewer": {"web-pictures"},
	"conflict": {"merge-conflicts"},
}

// addSkillContext tells an agent which skills it has. The Lead chooses skills
// for others, so it gets the whole library with descriptions. Every other
// turn gets only the paths of its own.
func (e *Engine) addSkillContext(opts *runner.SessionOptions, role string, scope turnScope) error {
	library := e.cfg.Skills
	opts.ReadRoots = append(opts.ReadRoots, library.Root())
	paths := func(intro string, given []skills.Skill) {
		if len(given) > 0 {
			opts.DeveloperInstructions += "\n" + intro
		}
		for _, skill := range given {
			opts.DeveloperInstructions += "\n- " + skill.Name + ": " + skill.Path
		}
	}
	paths("Skills picked for this work. Read each one before you start, and follow it within your permissions:", scope.Picks)
	if scope.PicksOnly {
		library.Used(scope.Picks)
		return nil
	}
	own, _ := library.Pick(slices.DeleteFunc(slices.Clone(roleSkills[role]), func(name string) bool {
		return slices.ContainsFunc(scope.Picks, func(picked skills.Skill) bool { return picked.Name == name })
	}))
	paths("Skills for your role. Open one when it applies:", own)
	library.Used(slices.Concat(scope.Picks, own))
	if role != "lead" {
		return nil
	}
	list, err := library.List()
	if err != nil {
		return err
	}
	opts.DeveloperInstructions += "\nThe whole skill library. A skill is at " + filepath.Join(library.Root(), "<name>", "SKILL.md") + ":"
	for _, skill := range list {
		if !skill.Archived {
			name := skill.Name
			if skill.Source == skills.Learned {
				name += " (learned)"
			}
			opts.DeveloperInstructions += "\n- " + name + ": " + skill.Description
		}
	}
	return nil
}

// settlePartSkills takes the names the library doesn't have off a part, with a
// note in its thread.
func (e *Engine) settlePartSkills(ctx context.Context, s *projectState, part partSpec) (partSpec, error) {
	_, missing := e.cfg.Skills.Pick(part.Skills)
	if len(missing) == 0 {
		return part, nil
	}
	if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
		ChannelID: "thread:" + store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID), ClientID: "missing-optional-skills",
		Text: "This part will continue without skills that aren’t available in the library. Skipped " + learningTail(strings.Join(missing, ", ")) + ".",
	}); err != nil {
		return part, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	part = part.withoutSkills(missing)
	s.Plan.Parts[slices.IndexFunc(s.Plan.Parts, func(planned partSpec) bool { return planned.ID == part.ID })] = part
	return part, e.saveLocked(ctx, s)
}

func (p partSpec) withoutSkills(names []string) partSpec {
	p.Skills = slices.DeleteFunc(slices.Clone(p.Skills), func(name string) bool { return slices.Contains(names, name) })
	return p
}

func (e *Engine) personalSkillPlanningNote() string {
	names := e.cfg.Skills.Personal()
	if len(names) == 0 {
		return ""
	}
	data, _ := json.Marshal(names)
	return "\nPersonal skills (the operator's own; the app asks them before a part uses one): " + string(data)
}

// offerPersonalSkills asks on the access card before a part uses one of the
// operator's own skills that isn't in the library yet. The parts that use it
// wait for the card, like any part that needs access.
func (e *Engine) offerPersonalSkills(ctx context.Context, s *projectState) error {
	personal := e.cfg.Skills.Personal()
	for _, part := range s.Plan.Parts {
		if _, done := s.Completed[part.ID]; done {
			continue
		}
		for _, name := range part.Skills {
			if !slices.Contains(personal, name) {
				continue
			}
			if _, err := e.pauseForPermission(ctx, s, &accessNeed{access: "skill", server: name}, part.ID); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// settleSkillImport ends a skill card. Allow copies the skill into the
// library, where the parts find it by name. Deny takes it off the parts.
func (e *Engine) settleSkillImport(ctx context.Context, s *projectState, allowed bool, answers ...string) error {
	name := s.Wait.Payload.Grant.SkillName
	if allowed {
		if err := e.cfg.Skills.Import([]string{name}); err != nil {
			allowed = false
			if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: s.ChannelID, Detail: err.Error(),
				Text: "I couldn't copy your skill " + name + ", so the work goes on without it."}); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !allowed {
		for i, part := range s.Plan.Parts {
			s.Plan.Parts[i] = part.withoutSkills([]string{name})
		}
	}
	s.Wait = nil
	return e.saveLocked(ctx, s, answers...)
}
