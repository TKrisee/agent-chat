package skills

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/TKrisee/agent-chat/internal/store"
)

var hashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type Manager struct {
	db         *store.Store
	root       string
	ctx        context.Context
	mu         sync.Mutex
	local      map[string]localCandidate
	refreshing map[string]bool
	localRoots func() []LocalRoot
}

type Selection struct {
	ID, Name, Description, Version, Path, SourceLabel string
	External, Immutable                               bool
}

type Draft struct {
	Name, Description, Body, SourceLabel string
}

type Learning struct {
	ID, BaseVersion, Body string
}

type Use struct {
	ID, Version, AttemptID string
	FirstTryPass           bool
	ObservedFiles          []string
}

func Open(ctx context.Context, dataDirectory string, database *store.Store, embedded fs.FS) (*Manager, error) {
	if !filepath.IsAbs(dataDirectory) || database == nil {
		return nil, store.ErrInvalid
	}
	root := filepath.Join(dataDirectory, "skills")
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	m := &Manager{db: database, root: root, ctx: ctx, local: map[string]localCandidate{}, refreshing: map[string]bool{}}
	if embedded != nil {
		entries, err := fs.ReadDir(embedded, ".")
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			folder, err := fs.Sub(embedded, entry.Name())
			if err != nil {
				return nil, err
			}
			files, err := loadTree(folder)
			if err != nil {
				return nil, err
			}
			label, commit := "Agent Chat", ""
			if files["LICENSE"] != nil {
				label, commit = "pstack (MIT)", "b5041504c48fc9b357237d79e1fb6ebcbfe277ce"
			}
			name, _, err := metadata(files["SKILL.md"])
			if err != nil {
				return nil, err
			}
			state := store.SkillStatus{ID: stableID("seed", name), SourceLabel: label, SourceCommit: commit, State: "active"}
			current, archive, err := m.db.ExportSkill(ctx, state.ID)
			if err == nil {
				// Pin vendored skills back to the exact embedded source. Older
				// learned versions and all evidence stay in the database.
				if commit != "" || m.canUpgradeMilestonesSeed(current, archive) {
					if _, err := m.save(ctx, state, files); err != nil {
						return nil, err
					}
					continue
				}
				if _, err := m.ensure(ctx, current); err != nil {
					return nil, err
				}
				continue
			}
			if !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if _, err := m.save(ctx, state, files); err != nil {
				return nil, err
			}
		}
	}
	if err := m.indexSkillCommands(ctx); err != nil {
		return nil, err
	}
	if err := m.reindex(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

// Update only known, unchanged house copies. Versions learned or edited
// locally remain selected and earlier versions and evidence remain available.
func (m *Manager) canUpgradeMilestonesSeed(current store.SkillStatus, archive []byte) bool {
	if current.ID != stableID("seed", "milestones") || current.State != "active" || current.External {
		return false
	}
	const original = "b34da3b10cf46074a36ee26d35b15b7e7354b90aaf1d9919ced734d17075b623"
	files, err := decodeArchive(archive)
	if err != nil || len(files) != 1 {
		return false
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(files["SKILL.md"]))
	const shipped = "c8ec9dd43cace71cb6b02e9c79267800aeb4f0b9820bd1118c37469a0cefb8eb"
	if digest != original && digest != shipped {
		return false
	}
	path := m.entry(current).Path
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	actual, err := os.ReadFile(path)
	return err == nil && fmt.Sprintf("%x", sha256.Sum256(actual)) == digest
}

func stableID(source, name string) string {
	sum := sha256.Sum256([]byte(source + "\x00" + name))
	return hex.EncodeToString(sum[:])
}

func (m *Manager) IndexPath() string { return filepath.Join(m.root, "INDEX.md") }

func (m *Manager) skillFolder(id, version string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(m.root, hex.EncodeToString(sum[:]), version)
}

func (m *Manager) save(ctx context.Context, item store.SkillStatus, files skillFiles) (Selection, error) {
	version, err := m.prepareVersion(item, files)
	if err != nil {
		return Selection{}, err
	}
	if err := m.db.SaveSkillVersion(ctx, version.Item, version.Archive); err != nil {
		return Selection{}, err
	}
	return m.entry(version.Item), nil
}

func (m *Manager) prepareVersion(item store.SkillStatus, files skillFiles) (store.SkillVersionInput, error) {
	name, description, err := metadata(files["SKILL.md"])
	if err != nil {
		return store.SkillVersionInput{}, err
	}
	delete(files, "agentchat-skill.json")
	archive, err := zipFiles(files)
	if err != nil {
		return store.SkillVersionInput{}, err
	}
	digest := sha256.Sum256(archive)
	item.Name, item.Description, item.Version = name, description, hex.EncodeToString(digest[:])
	command := suggestSkillCommand(item, files["SKILL.md"])
	item.Command = &command
	if !item.External {
		if err := m.materialize(item, files); err != nil {
			return store.SkillVersionInput{}, err
		}
	}
	return store.SkillVersionInput{Item: item, Archive: archive}, nil
}

func (m *Manager) materialize(item store.SkillStatus, files skillFiles) error {
	if !hashPattern.MatchString(item.Version) {
		return store.ErrInvalid
	}
	target := m.skillFolder(item.ID, item.Version)
	// An existing app-owned version is immutable. A missing file triggers repair.
	complete := true
	for name, data := range files {
		actual, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(name)))
		if err != nil || string(actual) != string(data) {
			complete = false
			break
		}
	}
	if complete {
		return nil
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".skill-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for name, data := range files {
		if !safePath(name) {
			return store.ErrInvalid
		}
		file := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(file, data, 0600); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(target); err == nil {
		previous := tmp + "-old"
		if err := os.Rename(target, previous); err != nil {
			return err
		}
		if err := os.Rename(tmp, target); err != nil {
			_ = os.Rename(previous, target)
			return err
		}
		return os.RemoveAll(previous)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(tmp, target)
}

func (m *Manager) entry(item store.SkillStatus) Selection {
	entry := Selection{ID: item.ID, Name: item.Name, Description: item.Description, Version: item.Version, External: item.External, Immutable: item.SourceCommit != "" || item.SourceID != "" || item.External, SourceLabel: item.SourceLabel}
	if !item.External {
		entry.Path = filepath.Join(m.skillFolder(item.ID, item.Version), "SKILL.md")
	}
	return entry
}

func (m *Manager) ensure(ctx context.Context, item store.SkillStatus) (Selection, error) {
	entry := m.entry(item)
	if info, err := os.Lstat(entry.Path); err == nil && info.Mode().IsRegular() {
		return entry, nil
	}
	current, archive, err := m.db.ExportSkill(ctx, item.ID)
	if err != nil {
		return Selection{}, err
	}
	files, err := decodeArchive(archive)
	if err != nil {
		return Selection{}, err
	}
	if err := m.materialize(current, files); err != nil {
		return Selection{}, err
	}
	return m.entry(current), nil
}

func tokens(text string) []string {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	return slices.DeleteFunc(fields, func(word string) bool { return len(word) < 3 })
}

func (m *Manager) Select(ctx context.Context, query string, limit int) ([]Selection, error) {
	if limit < 1 || limit > 30 {
		return nil, store.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	library, err := m.db.Skills(ctx)
	if err != nil {
		return nil, err
	}
	queryTokens := map[string]bool{}
	for _, word := range tokens(query) {
		queryTokens[word] = true
	}
	type ranked struct {
		item  store.SkillStatus
		score int
	}
	candidates := []ranked{}
	for _, item := range library.Skills {
		if item.State == "archived" || (item.External && !isPinnedCandidate(library, item)) {
			continue
		}
		score := 0
		for _, word := range tokens(item.Name) {
			if queryTokens[word] {
				score += 4
			}
		}
		for _, word := range tokens(item.Description) {
			if queryTokens[word] {
				score++
			}
		}
		if score > 0 {
			candidates = append(candidates, ranked{item, score})
		}
	}
	slices.SortFunc(candidates, func(a, b ranked) int {
		if a.item.External != b.item.External {
			if a.item.External {
				return 1
			}
			return -1
		}
		if a.score == b.score {
			return strings.Compare(a.item.Name, b.item.Name)
		}
		return b.score - a.score
	})
	results := []Selection{}
	for _, candidate := range candidates {
		if candidate.item.External {
			if len(results) > 0 && !results[0].External {
				break
			}
			results = append(results, m.entry(candidate.item))
			if len(results) == limit {
				break
			}
			continue
		}
		entry, err := m.ensure(ctx, candidate.item)
		if err != nil {
			continue
		}
		results = append(results, entry)
		if len(results) == limit {
			break
		}
	}
	return results, nil
}

func (m *Manager) Resolve(ctx context.Context, names []string) ([]Selection, error) {
	if len(names) > 30 {
		return nil, store.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	library, err := m.db.Skills(ctx)
	if err != nil {
		return nil, err
	}
	out := []Selection{}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		var candidate *store.SkillStatus
		for _, item := range library.Skills {
			if item.State == "archived" || (item.External && !isPinnedCandidate(library, item)) || (item.Name != name && item.ID != name) {
				continue
			}
			if candidate != nil {
				return nil, fmt.Errorf("skill name %q is ambiguous", name)
			}
			candidate = &item
		}
		if candidate == nil {
			return nil, fmt.Errorf("skill %q: %w", name, store.ErrNotFound)
		}
		if candidate.External {
			archive, err := m.db.SkillVersion(ctx, candidate.ID, candidate.Version)
			if err != nil {
				return nil, err
			}
			files, err := decodeArchive(archive)
			if err != nil {
				return nil, err
			}
			if err := m.materialize(*candidate, files); err != nil {
				return nil, err
			}
			item, err := m.db.AdoptSkill(ctx, candidate.ID, candidate.Version)
			if err != nil {
				return nil, err
			}
			candidate = &item
			if err := m.reindex(ctx); err != nil {
				return nil, err
			}
		}
		entry, err := m.ensure(ctx, *candidate)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, nil
}

func isPinnedCandidate(library store.SkillLibrary, item store.SkillStatus) bool {
	for _, source := range library.Sources {
		if source.ID == item.SourceID {
			return source.Includes(item)
		}
	}
	return false
}

func (m *Manager) reindex(ctx context.Context) error {
	library, err := m.db.Skills(ctx)
	if err != nil {
		return err
	}
	slices.SortFunc(library.Skills, func(a, b store.SkillStatus) int { return strings.Compare(a.Name, b.Name) })
	var index strings.Builder
	index.WriteString("# Skill index\n")
	for _, item := range library.Skills {
		if item.State == "archived" || item.External {
			continue
		}
		entry, err := m.ensure(ctx, item)
		if err != nil {
			continue
		}
		fmt.Fprintf(&index, "- %s: %s (%s) %s\n", entry.Name, entry.Description, item.State, entry.Path)
	}
	tmp, err := os.CreateTemp(m.root, ".index-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.WriteString(index.String())
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), m.IndexPath())
}

func (m *Manager) Create(ctx context.Context, input Draft) (Selection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !namePattern.MatchString(input.Name) || strings.TrimSpace(input.Description) == "" || len(input.Description) > 500 ||
		strings.ContainsAny(input.Description, "\r\n\x00") || strings.TrimSpace(input.Body) == "" {
		return Selection{}, store.ErrInvalid
	}
	id := stableID("draft", input.Name)
	files := skillFiles{"SKILL.md": []byte("---\nname: " + input.Name + "\ndescription: " + strconv.Quote(input.Description) + "\n---\n\n" + input.Body + "\n")}
	library, err := m.db.Skills(ctx)
	if err != nil {
		return Selection{}, err
	}
	for _, existing := range library.Skills {
		if existing.Name != input.Name {
			continue
		}
		if existing.ID == id {
			_, archive, err := m.db.ExportSkill(ctx, id)
			if err != nil {
				return Selection{}, err
			}
			known, err := decodeArchive(archive)
			if err == nil && string(known["SKILL.md"]) == string(files["SKILL.md"]) {
				return m.ensure(ctx, existing)
			}
		}
		return Selection{}, store.ErrInvalid
	}
	label := input.SourceLabel
	if label == "" {
		label = "Project draft"
	}
	entry, err := m.save(ctx, store.SkillStatus{ID: id, SourceLabel: label, State: "provisional"}, files)
	if err != nil {
		return Selection{}, err
	}
	return entry, m.reindex(ctx)
}

func (m *Manager) ApplyLearning(ctx context.Context, input Learning) (Selection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, archive, err := m.db.ExportSkill(ctx, input.ID)
	if err != nil {
		return Selection{}, err
	}
	if item.SourceCommit != "" || item.SourceID != "" || item.External {
		return Selection{}, store.ErrInvalid
	}
	if item.State == "archived" || strings.TrimSpace(input.Body) == "" {
		return Selection{}, store.ErrInvalid
	}
	files, err := decodeArchive(archive)
	if err != nil {
		return Selection{}, err
	}
	entry := []byte("---\nname: " + item.Name + "\ndescription: " + strconv.Quote(item.Description) + "\n---\n\n" + input.Body + "\n")
	if item.Version != input.BaseVersion {
		if string(files["SKILL.md"]) == string(entry) {
			return m.ensure(ctx, item)
		}
		return Selection{}, store.ErrInvalid
	}
	files["SKILL.md"] = entry
	result, err := m.save(ctx, item, files)
	if err != nil {
		return Selection{}, err
	}
	return result, m.reindex(ctx)
}

func (m *Manager) RecordUse(ctx context.Context, input Use) error {
	files := []string{}
	archive, err := m.db.SkillVersion(ctx, input.ID, input.Version)
	if err != nil {
		return err
	}
	items, err := decodeArchive(archive)
	if err != nil {
		return err
	}
	for _, name := range input.ObservedFiles {
		if !safePath(name) {
			continue
		}
		if _, ok := items[name]; ok {
			files = append(files, name)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.db.RecordSkillUse(ctx, input.ID, input.Version, input.AttemptID, input.FirstTryPass, files); err != nil {
		return err
	}
	return m.reindex(ctx)
}

func (m *Manager) Export(ctx context.Context, id string) ([]byte, error) {
	if id != "" {
		files, err := m.exportFiles(ctx, id)
		if err != nil {
			return nil, err
		}
		return zipFiles(files)
	}
	library, err := m.db.Skills(ctx)
	if err != nil {
		return nil, err
	}
	out := skillFiles{}
	var total int64
	for _, item := range library.Skills {
		files, err := m.exportFiles(ctx, item.ID)
		if err != nil {
			return nil, err
		}
		dir := item.Name + "-" + stableID("export", item.ID)[:8]
		for name, data := range files {
			total += int64(len(data))
			if total > store.MaxAttachmentBytes {
				return nil, store.ErrInvalid
			}
			out[dir+"/"+name] = data
		}
	}
	return zipFiles(out)
}

// Files returns the stored files of one library skill version for the
// read-only skill reader, without the export's provenance sidecar.
func (m *Manager) Files(ctx context.Context, id string) (map[string][]byte, error) {
	item, archive, err := m.db.ExportSkill(ctx, id)
	if err != nil {
		return nil, err
	}
	if item.External {
		return nil, store.ErrNotFound
	}
	files, err := decodeArchive(archive)
	if err != nil {
		return nil, err
	}
	delete(files, "agentchat-skill.json")
	return files, nil
}

func (m *Manager) exportFiles(ctx context.Context, id string) (skillFiles, error) {
	item, archive, err := m.db.ExportSkill(ctx, id)
	if err != nil {
		return nil, err
	}
	files, err := decodeArchive(archive)
	if err != nil {
		return nil, err
	}
	provenance, err := json.Marshal(struct {
		Name, Version, SourceLabel, SourceCommit string
	}{item.Name, item.Version, item.SourceLabel, item.SourceCommit})
	if err != nil {
		return nil, err
	}
	files["agentchat-skill.json"] = provenance
	return files, nil
}

// ResolveInvocation loads the version fixed when an operator sent the skill,
// even if a subsequent edit or refresh selected another version.
func (m *Manager) ResolveInvocation(ctx context.Context, id, version string) (Selection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, _, err := m.db.ExportSkill(ctx, id)
	if err != nil {
		return Selection{}, err
	}
	if item.External {
		return Selection{}, store.ErrNotFound
	}
	raw, err := m.db.SkillVersion(ctx, id, version)
	if err != nil {
		return Selection{}, err
	}
	files, err := decodeArchive(raw)
	if err != nil {
		return Selection{}, err
	}
	name, description, err := metadata(files["SKILL.md"])
	if err != nil {
		return Selection{}, err
	}
	item.Name, item.Description, item.Version = name, description, version
	if err := m.materialize(item, files); err != nil {
		return Selection{}, err
	}
	return m.entry(item), nil
}
