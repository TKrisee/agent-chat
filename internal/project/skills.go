package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type turnScope struct {
	CompositeReadRoots                             []string
	WarmReadRoots                                  []string
	UseHomeFolder                                  bool
	ProjectID, AvoidProvider, SkillQuery           string
	ReadRoots                                      []string
	Picks                                          []skills.Selection
	Pinned                                         bool
	ReplyOnly, EffortExplicit, Narrow              bool
	StatusOnly, OfflineOnly, Image, AttachmentOnly bool
	mcpDirectory                                   string
	mcpRepository                                  workspace.Project
	mcpChannels                                    []string
	mcpRecords                                     map[string]store.MCPRuntimeServer
	// appTools are app-served MCP tools (consult, review) for this session.
	appTools []mcpproxy.Internal
}

func validatePartSkills(part partSpec) error {
	seen := map[string]bool{}
	for _, name := range part.Skills {
		if strings.TrimSpace(name) != name || name == "" || seen[name] {
			return fmt.Errorf("skill names must be distinct and nonblank")
		}
		seen[name] = true
	}
	if draft := part.NewSkill; draft != nil {
		if strings.TrimSpace(draft.Name) == "" || strings.TrimSpace(draft.Description) == "" || strings.TrimSpace(draft.Body) == "" {
			return fmt.Errorf("a new skill requires a name, description and body")
		}
		seen[draft.Name] = true
	}
	if len(seen) > 3 {
		return fmt.Errorf("choose at most three part skills")
	}
	return nil
}

func roleSkills(role string) []string {
	return map[string][]string{
		"intake":   {"in-your-own-words", "sharpen", "reframe", "principle-sequence-verifiable-units", "principle-never-block-on-the-human", "milestones", "check-commands", "unslop", "principle-experience-first"},
		"lead":     {"principle-never-block-on-the-human", "principle-subtract-before-you-add", "principle-sequence-verifiable-units", "principle-prove-it-works", "milestones", "check-commands", "review", "in-your-own-words", "sharpen", "unslop", "principle-experience-first", "principle-test-behavior-not-implementation", "principle-attack-the-premise", "bro", "ketchup", store.SeedSkillID("principle-separate-before-serializing-shared-state")},
		"worker":   {"principle-prove-it-works", "principle-fix-root-causes", "principle-subtract-before-you-add", "report", "principle-test-behavior-not-implementation", "principle-attack-the-premise", "tdd"},
		"narrow":   {"principle-prove-it-works", "principle-fix-root-causes", "principle-subtract-before-you-add", "report", "principle-test-behavior-not-implementation", "principle-attack-the-premise", "tdd"},
		"conflict": {"merge-conflicts"},
		"learning": {"skill-writing", store.SeedSkillID("principle-encode-lessons-in-structure")},
	}[role]
}

func (e *Engine) addSkillContext(ctx context.Context, opts *runner.SessionOptions, role string, scope turnScope) error {
	assigned := scope.Picks
	if !scope.Pinned {
		required, err := e.cfg.Skills.Resolve(ctx, roleSkills(role))
		if err != nil {
			return err
		}
		required = slices.DeleteFunc(required, func(rolePick skills.Selection) bool {
			return slices.ContainsFunc(assigned, func(explicit skills.Selection) bool { return explicit.Name == rolePick.Name })
		})
		assigned = append(required, assigned...)
	}
	if role == "lead" && !scope.Pinned && !scope.ReplyOnly {
		architect, err := e.cfg.Skills.Resolve(ctx, []string{store.SeedSkillID("architect")})
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if len(architect) != 0 {
			assigned = append(assigned, architect...)
			opts.DeveloperInstructions += "\nUse architect only when planning a large or open-ended app. Sketch locally; never run arena or delegate."
		}
	}
	index := e.cfg.Skills.IndexPath()
	opts.ReadRoots = append(opts.ReadRoots, filepath.Dir(index))
	lines := []string{"Skill index: " + index}
	for _, skill := range assigned {
		path, err := filepath.EvalSymlinks(skill.Path)
		if err != nil {
			return err
		}
		line := skill.Name + ": " + path
		if !slices.Contains(opts.SkillPaths, path) {
			opts.SkillPaths = append(opts.SkillPaths, path)
		}
		if !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	opts.DeveloperInstructions += "\nOpen the relevant skill paths only. Skills offer guidance within this channel's existing permissions:\n" + strings.Join(lines, "\n")
	if scope.SkillQuery != "" {
		shortlist, err := e.cfg.Skills.Select(ctx, scope.SkillQuery, 30)
		if err != nil {
			return err
		}
		for _, skill := range shortlist {
			source := ""
			if skill.External {
				source = " (external, pinned by the app)"
			}
			opts.DeveloperInstructions += fmt.Sprintf("\nSkill candidate %q%s, description %q", skill.Name, source, skill.Description)
		}
	}
	return nil
}

func (e *Engine) pinPartSkills(ctx context.Context, s *projectState, part partSpec) error {
	if e.cfg.Skills == nil || s.PartSkills[part.ID] != nil {
		return nil
	}
	role := "worker"
	if part.Narrow {
		role = "narrow"
	}
	names := append(roleSkills(role), part.Skills...)
	for i, name := range names {
		if name == "correct" {
			names[i] = store.SeedSkillID(name)
		}
	}

	if draft := part.NewSkill; draft != nil {
		_, err := e.cfg.Skills.Create(ctx, skills.Draft{
			Name: draft.Name, Description: draft.Description, Body: skillBody(draft.Body),
			SourceLabel: "Project plan",
		})
		if err != nil {
			return fmt.Errorf("save new skill %q: %w", draft.Name, err)
		}
		if !slices.Contains(names, draft.Name) {
			names = append(names, draft.Name)
		}
	}
	pinned, err := e.cfg.Skills.Resolve(ctx, names)
	if err != nil {
		return fmt.Errorf("part %s skill selection: %w", part.ID, err)
	}
	if s.PartSkills == nil {
		s.PartSkills = map[string][]skills.Selection{}
	}
	s.PartSkills[part.ID] = pinned
	return e.save(ctx, s, "")
}

func skillStack(folder string) string {
	exists := func(name string) bool {
		info, err := os.Lstat(filepath.Join(folder, name))
		return err == nil && info.Mode()&os.ModeSymlink == 0
	}
	var stack []string
	if exists("go.mod") {
		stack = append(stack, "Go")
	}
	if exists("composer.json") {
		stack = append(stack, "PHP Composer")
		if exists("artisan") {
			stack = append(stack, "Laravel")
		}
	}
	if exists("ProjectSettings") {
		stack = append(stack, "Unity")
	}
	if exists("pyproject.toml") {
		stack = append(stack, "Python")
	}
	if exists("Cargo.toml") {
		stack = append(stack, "Rust")
	}
	if manifest := filepath.Join(folder, "package.json"); exists("package.json") {
		stack = append(stack, "Node JavaScript")
		info, err := os.Lstat(manifest)
		if err == nil && info.Mode().IsRegular() && info.Size() <= 65536 {
			if file, err := os.Open(manifest); err == nil {
				var packageJSON struct {
					Dependencies, DevDependencies map[string]json.RawMessage
				}
				err := json.NewDecoder(io.LimitReader(file, 65537)).Decode(&packageJSON)
				_ = file.Close()
				if err == nil {
					for _, name := range []string{"react", "vite", "typescript", "svelte", "vue"} {
						if packageJSON.Dependencies[name] != nil || packageJSON.DevDependencies[name] != nil {
							stack = append(stack, name)
						}
					}
				}
			}
		}
	}
	return strings.Join(stack, " ")
}

func skillBody(text string) string {
	text = strings.TrimSpace(text)
	if rest, ok := strings.CutPrefix(text, "---\n"); ok {
		if _, body, found := strings.Cut(rest, "\n---\n"); found {
			return strings.TrimSpace(body)
		}
	}
	return text
}
