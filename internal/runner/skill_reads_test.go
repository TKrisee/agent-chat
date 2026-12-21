package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func skillFixture(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(path, []byte("synthetic skill"), 0600); err != nil {
		t.Fatal(err)
	}
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return actual
}

func TestCodexSkillReadRequiresSuccessfulSingleActionOnSuppliedSkill(t *testing.T) {
	root := t.TempDir()
	supplied := skillFixture(t, root, "supplied")
	unlisted := skillFixture(t, root, "unlisted")
	turn := &Turn{session: &session{skills: suppliedSkills([]string{supplied}), opt: SessionOptions{CWD: filepath.Dir(supplied)}}}
	observe := func(method, exit, status, path string, multi bool) {
		actions := []map[string]string{{"type": "read", "path": path}}
		if multi {
			actions = append(actions, map[string]string{"type": "unknown"})
		}
		params, _ := json.Marshal(map[string]any{"item": map[string]any{"status": status, "commandActions": actions}})
		turn.observeCodexSkill(frame{method: method, exit: exit, params: string(params)})
	}
	observe("item/started", "0", "completed", supplied, false)
	observe("item/completed", "1", "completed", supplied, false)
	observe("item/completed", "0", "failed", supplied, false)
	observe("item/completed", "0", "completed", supplied, true)
	observe("item/completed", "0", "completed", unlisted, false)
	if len(turn.skillReads.evidence()) != 0 {
		t.Fatal("unverified Codex read was observed")
	}
	observe("item/completed", "0", "completed", "SKILL.md", false)
	observe("item/completed", "0", "completed", supplied, false)
	if reads := turn.skillReads.evidence(); len(reads) != 1 || reads[0] != supplied {
		t.Fatalf("successful Codex read evidence=%v", reads)
	}
}

func TestClaudeSkillReadRequiresMatchingSuccessfulResultAndActualPath(t *testing.T) {
	root := t.TempDir()
	supplied := skillFixture(t, root, "supplied")
	unlisted := skillFixture(t, root, "unlisted")
	channel := &claudeChannel{skills: suppliedSkills([]string{supplied}), opts: SessionOptions{CWD: filepath.Dir(supplied)}}
	run := &claudeRun{}
	track := func(id, path string) {
		input, _ := json.Marshal(map[string]string{"file_path": path})
		channel.trackSkillRead(run, id, input)
	}
	observe := func(id, path string, failed bool) {
		message, _ := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed}}})
		raw, _ := json.Marshal(map[string]any{"file": map[string]string{"filePath": path}})
		channel.observeClaudeSkill(run, claudeFrame{Message: message, ToolResult: raw})
	}
	track("listed", "SKILL.md")
	observe("other", supplied, false)
	observe("listed", unlisted, false)
	track("error", supplied)
	observe("error", supplied, true)
	track("no-provider-path", supplied)
	observe("no-provider-path", "", false)
	observe("no-provider-path", supplied, false)
	track("not-selected", unlisted)
	observe("not-selected", unlisted, false)
	if len(run.skillReads.evidence()) != 0 {
		t.Fatal("unverified Claude read was observed")
	}
	track("actual", supplied)
	observe("actual", supplied, false)
	if reads := run.skillReads.evidence(); len(reads) != 1 || reads[0] != supplied {
		t.Fatalf("successful Claude read evidence=%v", reads)
	}
}
