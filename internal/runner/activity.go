package runner

import (
	"encoding/json"
	"path/filepath"
	"strings"
)

// Activity is a sanitized item update. Path, when present, is relative to the
// session workspace. Terminal events end any activity still shown for a turn.
type Activity struct {
	Kind, Label, Path string
	Active            bool
	Succeeded         *bool
}

func (t *Turn) observeCodexActivity(f frame) {
	if f.item == "" {
		return
	}
	switch f.method {
	case "item/started":
		if activity := codexActivity(t.session.opt.CWD, f); activity != nil {
			if t.activities == nil {
				t.activities = make(map[string]Activity)
			}
			t.activities[f.item] = *activity
			t.emitLocked(Event{Kind: EventActivity, ItemID: f.item, Activity: activity})
		}
	case "item/completed":
		activity, found := t.activities[f.item]
		delete(t.activities, f.item)
		if f.kind == "webSearch" {
			activity, found = *codexActivity(t.session.opt.CWD, f), true
		}
		if found {
			activity.Active = false
			t.emitLocked(Event{Kind: EventActivity, ItemID: f.item, Activity: &activity})
		}
	}
}

func codexActivity(root string, f frame) *Activity {
	activity := Activity{Active: true}
	switch f.kind {
	case "reasoning", "agentMessage":
		activity.Kind, activity.Label = "working", "Working"
	case "fileChange":
		activity.Kind, activity.Label = "editing", "Editing files"
		var details struct {
			Item struct{ Changes []struct{ Path string } }
		}
		if json.Unmarshal([]byte(f.params), &details) == nil && len(details.Item.Changes) == 1 {
			activity.Path = activityPath(root, details.Item.Changes[0].Path)
		}
	case "commandExecution":
		activity.Kind, activity.Label = "command", "Running a command"
		if label := knownTestCommand(f.command); label != "" {
			activity.Kind, activity.Label = "testing", label
		}
	case "webSearch":
		var details struct {
			Item struct{ Action struct{ Type string } }
		}
		_ = json.Unmarshal([]byte(f.params), &details)
		switch details.Item.Action.Type {
		case "openPage", "findInPage":
			activity.Kind, activity.Label = "web-read", "Reading a web page"
		case "search":
			activity.Kind, activity.Label = "web-search", "Searching the web"
		default:
			activity.Kind, activity.Label = "web", "Looking up information"
		}
	case "mcpToolCall", "dynamicToolCall":
		activity.Kind, activity.Label = "command", "Using a tool"
	default:
		return nil
	}
	return &activity
}

func knownTestCommand(command string) string {
	// Codex can report the shell wrapper as part of the command. Recognize
	// only known wrappers and inspect the first two/three words inside them.
	for _, prefix := range []string{"/bin/zsh -lc ", "/bin/bash -lc ", "/bin/sh -c "} {
		if strings.HasPrefix(command, prefix) {
			command = strings.TrimPrefix(command, prefix)
			if len(command) < 2 || (command[0] != '\'' && command[0] != '"') || command[0] != command[len(command)-1] {
				return ""
			}
			command = command[1 : len(command)-1]
			break
		}
	}
	if strings.ContainsAny(command, "|;&`\n\r") || strings.Contains(command, "$(") {
		return ""
	}
	words := strings.Fields(command)
	if len(words) >= 2 {
		switch words[0] + " " + words[1] {
		case "go test":
			return "Running go test"
		case "npm test", "npm run":
			if words[1] == "test" || (len(words) >= 3 && words[2] == "test") {
				return "Running npm test"
			}
		case "cargo test":
			return "Running cargo test"
		}
	}
	if len(words) > 0 && words[0] == "pytest" {
		return "Running pytest"
	}
	return ""
}

func activityPath(root, path string) string {
	if path == "" || root == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == "." || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) || len(relative) > 100 {
		return ""
	}
	relative = filepath.ToSlash(relative)
	for _, char := range relative {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9' || strings.ContainsRune("/._- ", char)) {
			return ""
		}
	}
	return relative
}

func (s *claudeChannel) claudeWorkingLocked(r *claudeRun) {
	if r.working || len(r.activityTools) != 0 {
		return
	}
	r.working = true
	s.emitLocked(r, Event{Kind: EventActivity, ItemID: "model", Activity: &Activity{Kind: "working", Label: "Working", Active: true}})
}

func (s *claudeChannel) startClaudeActivityLocked(r *claudeRun, id, tool string, input json.RawMessage) {
	if id == "" {
		return
	}
	activity := Activity{Active: true}
	switch tool {
	case "Read", "Glob", "Grep":
		activity.Kind, activity.Label = "reading", "Reading files"
	case "Edit", "Write":
		activity.Kind, activity.Label = "editing", "Editing files"
	case "WebSearch":
		activity.Kind, activity.Label = "web-search", "Searching the web"
	case "WebFetch":
		activity.Kind, activity.Label = "web-read", "Reading a web page"
	default:
		return
	}
	if tool == "Read" || tool == "Edit" || tool == "Write" {
		var fields struct {
			FilePath string `json:"file_path"`
		}
		if json.Unmarshal(input, &fields) == nil {
			activity.Path = activityPath(s.opts.CWD, fields.FilePath)
		}
	}
	if r.activityTools == nil {
		r.activityTools = make(map[string]Activity)
	}
	if r.working {
		r.working = false
		s.emitLocked(r, Event{Kind: EventActivity, ItemID: "model", Activity: &Activity{Kind: "working", Label: "Working"}})
	}
	r.activityTools[id] = activity
	s.emitLocked(r, Event{Kind: EventActivity, ItemID: id, Activity: &activity})
}

func (s *claudeChannel) finishClaudeActivitiesLocked(r *claudeRun, raw json.RawMessage) {
	if len(r.activityTools) == 0 {
		return
	}
	var message struct {
		Content []struct {
			Type    string
			ID      string `json:"tool_use_id"`
			IsError bool   `json:"is_error"`
		}
	}
	if json.Unmarshal(raw, &message) != nil {
		return
	}
	for _, block := range message.Content {
		if activity, found := r.activityTools[block.ID]; block.Type == "tool_result" && found {
			delete(r.activityTools, block.ID)
			activity.Active = false
			if activity.Kind == "web-search" || activity.Kind == "web-read" {
				succeeded := !block.IsError
				activity.Succeeded = &succeeded
			}
			s.emitLocked(r, Event{Kind: EventActivity, ItemID: block.ID, Activity: &activity})
		}
	}
}
