package skills

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

// LocalSkill is one of the operator's own skills on this computer.
type LocalSkill struct {
	Name     string `json:"name"`
	Source   string `json:"sourceLabel"`
	Imported bool   `json:"imported"` // the library has a skill with this name
	folder   string
}

// Local lists the skills in the folders where Claude Code, Codex and the
// shared agents convention keep them, including installed plugins. The first
// folder that has a name wins.
func (l *Library) Local() []LocalSkill {
	list := []LocalSkill{}
	home, err := os.UserHomeDir()
	if err != nil {
		return list
	}
	seen := map[string]bool{}
	for _, root := range []struct{ path, source string }{
		{".agents/skills", "Personal skills"},
		{".codex/skills", "Codex"},
		{".claude/skills", "Claude Code"},
		{".claude/plugins/cache/*/*/*/skills", "Installed plugin"},
		{".codex/plugins/cache/*/*/*/skills", "Installed plugin"},
	} {
		entries, _ := filepath.Glob(filepath.Join(home, filepath.FromSlash(root.path), "*", "SKILL.md"))
		for _, path := range entries {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			header, err := parse(data)
			if err != nil || seen[header.Name] {
				continue
			}
			seen[header.Name] = true
			_, err = l.read(header.Name)
			list = append(list, LocalSkill{Name: header.Name, Source: root.source, Imported: err == nil, folder: filepath.Dir(path)})
		}
	}
	slices.SortFunc(list, func(a, b LocalSkill) int { return strings.Compare(a.Name, b.Name) })
	return list
}

// Personal names the operator's own skills that the library doesn't have.
func (l *Library) Personal() []string {
	var names []string
	for _, skill := range l.Local() {
		if !skill.Imported {
			names = append(names, skill.Name)
		}
	}
	return names
}

// Import copies the operator's own skills into the library.
func (l *Library) Import(names []string) error {
	local := l.Local()
	for _, name := range names {
		i := slices.IndexFunc(local, func(skill LocalSkill) bool { return skill.Name == name })
		if i < 0 {
			return store.ErrNotFound
		}
		files, err := loadTree(os.DirFS(local[i].folder))
		if err != nil {
			return Refused("Could not copy " + name + ": " + err.Error())
		}
		if err := l.save(note{Source: local[i].Source}, files); err != nil {
			return err
		}
	}
	return nil
}
