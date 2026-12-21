package skills

import (
	"context"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

func suggestSkillCommand(item store.SkillStatus, entry []byte) bool {
	switch item.Name {
	case "stop", "pause", "resume", "model", "open":
		return false
	}
	if item.ID == stableID("seed", item.Name) {
		switch item.Name {
		case "bro", "ketchup", "sharpen", "reframe", "in-your-own-words", "tdd", "unslop", "status", "how", "why", "teach", "correct":
			return true
		}
	}
	if item.Description == "Use for /"+item.Name {
		return true
	}
	head, ok := strings.CutPrefix(strings.ReplaceAll(string(entry), "\r\n", "\n"), "---\n")
	if !ok {
		return false
	}
	header, _, closed := strings.Cut(head, "\n---\n")
	if !closed {
		return false
	}
	found := false
	for _, line := range strings.Split(header, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || key != "user-invocable" {
			continue
		}
		if found || strings.TrimSpace(value) != "true" {
			return false
		}
		found = true
	}
	return found
}

// Backfill existing rows once from their selected archives. Requests read
// indexed metadata and never walk skill directories or decode archives.
func (m *Manager) indexSkillCommands(ctx context.Context) error {
	index, err := m.db.Skills(ctx)
	if err != nil {
		return err
	}
	for _, item := range index.Skills {
		if item.Command != nil && (item.ID != stableID("seed", "status") || *item.Command) {
			continue
		}
		raw, err := m.db.SkillVersion(ctx, item.ID, item.Version)
		if err != nil {
			return err
		}
		files, err := decodeArchive(raw)
		if err != nil {
			return err
		}
		name, description, err := metadata(files["SKILL.md"])
		if err != nil {
			return err
		}
		item.Name, item.Description = name, description
		command := suggestSkillCommand(item, files["SKILL.md"])
		item.Command = &command
		if err := m.db.SaveSkillVersion(ctx, item, raw); err != nil {
			return err
		}
	}
	return nil
}
