package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type suppliedSkill struct {
	canonical string
	info      os.FileInfo
}

type skillScope map[string]suppliedSkill

// Only explicit application-supplied SKILL.md files are inspected. An
// arbitrary provider path never triggers a filesystem lookup.
func suppliedSkills(paths []string) skillScope {
	if len(paths) == 0 {
		return nil
	}
	scope := make(skillScope)
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			continue
		}
		path = filepath.Clean(path)
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil || filepath.Base(canonical) != "SKILL.md" {
			continue
		}
		info, err := os.Stat(canonical)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		skill := suppliedSkill{canonical: canonical, info: info}
		scope[path], scope[canonical] = skill, skill
	}
	return scope
}

func (s skillScope) match(cwd, path string) string {
	if path == "" {
		return ""
	}
	for _, segment := range strings.Split(path, string(filepath.Separator)) {
		if segment == ".." {
			return ""
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	path = filepath.Clean(path)
	skill, ok := s[path]
	if !ok {
		return ""
	}
	actual, err := filepath.EvalSymlinks(path)
	if err != nil || actual != skill.canonical {
		return ""
	}
	info, err := os.Stat(actual)
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, skill.info) || info.Size() != skill.info.Size() || !info.ModTime().Equal(skill.info.ModTime()) {
		return ""
	}
	return actual
}

type skillReads map[string]bool

func (r *skillReads) add(path string) {
	if path == "" {
		return
	}
	if *r == nil {
		*r = make(skillReads)
	}
	(*r)[path] = true
}

func (r skillReads) evidence() []string {
	if len(r) == 0 {
		return nil
	}
	paths := make([]string, 0, len(r))
	for path := range r {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func (t *Turn) observeCodexSkill(f frame) {
	if len(t.session.skills) == 0 || f.method != "item/completed" || f.exit != "0" {
		return
	}
	var payload struct {
		Item struct {
			Status         string
			CommandActions []struct{ Type, Path string }
		}
	}
	if json.Unmarshal([]byte(f.params), &payload) != nil || payload.Item.Status != "completed" {
		return
	}
	actions := payload.Item.CommandActions
	// Exit zero alone does not prove execution of every action in a compound
	// shell command. Only record an unambiguous single typed read action.
	if len(actions) != 1 || actions[0].Type != "read" {
		return
	}
	t.skillReads.add(t.session.skills.match(t.session.opt.CWD, actions[0].Path))
}

func (s *claudeChannel) trackSkillRead(r *claudeRun, toolID string, input json.RawMessage) {
	if len(s.skills) == 0 || toolID == "" || len(r.skillTools) >= 128 {
		return
	}
	var requested struct {
		Path string `json:"file_path"`
	}
	if json.Unmarshal(input, &requested) != nil {
		return
	}
	canonical := s.skills.match(s.opts.CWD, requested.Path)
	if canonical == "" {
		return
	}
	if r.skillTools == nil {
		r.skillTools = make(map[string]string)
	}
	r.skillTools[toolID] = canonical
}

func (s *claudeChannel) observeClaudeSkill(r *claudeRun, f claudeFrame) {
	if len(r.skillTools) == 0 {
		return
	}
	var message struct {
		Content []struct {
			Type      string
			ToolUseID string `json:"tool_use_id"`
			IsError   bool   `json:"is_error"`
		}
	}
	if json.Unmarshal(f.Message, &message) != nil {
		return
	}
	var actual struct{ File struct{ FilePath string } }
	hasActual := json.Unmarshal(f.ToolResult, &actual) == nil && actual.File.FilePath != ""
	for _, block := range message.Content {
		if block.Type != "tool_result" {
			continue
		}
		expected, ok := r.skillTools[block.ToolUseID]
		if !ok {
			continue
		}
		delete(r.skillTools, block.ToolUseID)
		if hasActual && !block.IsError && expected == s.skills.match(s.opts.CWD, actual.File.FilePath) {
			r.skillReads.add(expected)
		}
	}
}
