package skills

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

type LocalRoot struct {
	Path, Label string
}

type localCandidate struct {
	path, id, label, name string
}

func (m *Manager) SetLocalDiscovery(roots func() []LocalRoot) {
	m.localRoots = roots
}

func (m *Manager) LocalImports(ctx context.Context) ([]store.LocalSkill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.localRoots == nil {
		return []store.LocalSkill{}, nil
	}
	state, err := m.db.Skills(ctx)
	if err != nil {
		return nil, err
	}
	imported := map[string]bool{}
	for _, item := range state.Skills {
		imported[item.ID] = true
	}
	candidates := map[string]localCandidate{}
	for _, source := range m.localRoots() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !filepath.IsAbs(source.Path) {
			continue
		}
		entries, err := os.ReadDir(source.Path)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() || len(candidates) >= 500 {
				continue
			}
			folder := filepath.Join(source.Path, entry.Name())
			root, err := os.OpenRoot(folder)
			if err != nil {
				continue
			}
			name, err := localSkillName(root)
			_ = root.Close()
			if err != nil {
				continue
			}
			id := stableID("local", folder)
			candidates[id] = localCandidate{path: folder, id: id, label: source.Label, name: name}
		}
	}
	m.local = candidates
	rows := []store.LocalSkill{}
	for _, candidate := range candidates {
		rows = append(rows, store.LocalSkill{ID: candidate.id, Name: candidate.name, SourceLabel: candidate.label, Imported: imported[candidate.id]})
	}
	slices.SortFunc(rows, func(a, b store.LocalSkill) int {
		if a.Name == b.Name {
			return strings.Compare(a.ID, b.ID)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return rows, nil
}

func localSkillName(root *os.Root) (string, error) {
	info, err := root.Lstat("SKILL.md")
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSkillEntry {
		return "", store.ErrInvalid
	}
	data, err := fs.ReadFile(root.FS(), "SKILL.md")
	if err != nil {
		return "", err
	}
	name, _, err := metadata(data)
	return name, err
}

func (m *Manager) Import(ctx context.Context, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	chosen := map[string]skillFiles{}
	for _, id := range ids {
		if _, ok := chosen[id]; ok {
			continue
		}
		candidate, ok := m.local[id]
		if !ok {
			return store.ErrNotFound
		}
		if _, _, err := m.db.ExportSkill(ctx, id); err == nil {
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		root, err := os.OpenRoot(candidate.path)
		if err != nil {
			return err
		}
		files, err := loadTree(root.FS())
		closeErr := root.Close()
		if err := errors.Join(err, closeErr); err != nil {
			return err
		}
		name, _, err := metadata(files["SKILL.md"])
		if err != nil || name != candidate.name {
			return store.ErrInvalid
		}
		chosen[id] = files
	}
	for id, files := range chosen {
		candidate := m.local[id]
		if _, err := m.save(ctx, store.SkillStatus{ID: id, SourceLabel: candidate.label, State: "provisional"}, files); err != nil {
			return err
		}
	}
	return m.reindex(ctx)
}

func (m *Manager) Upload(ctx context.Context, data []byte) (store.SkillStatus, error) {
	files, err := decodeArchive(data)
	if err != nil {
		return store.SkillStatus{}, err
	}
	return m.uploadFiles(ctx, files)
}

func (m *Manager) UploadFolder(ctx context.Context, inputs map[string][]byte) (store.SkillStatus, error) {
	files := skillFiles(inputs)
	if len(files) == 0 || len(files) > maxFiles {
		return store.SkillStatus{}, store.ErrInvalid
	}
	var total int64
	for name, data := range files {
		total += int64(len(data))
		if !safePath(name) || total > store.MaxAttachmentBytes {
			return store.SkillStatus{}, store.ErrInvalid
		}
		for folder := filepath.Dir(name); folder != "."; folder = filepath.Dir(folder) {
			if _, ok := files[folder]; ok {
				return store.SkillStatus{}, store.ErrInvalid
			}
		}
	}
	return m.uploadFiles(ctx, files)
}

func (m *Manager) uploadFiles(ctx context.Context, files skillFiles) (store.SkillStatus, error) {
	name, _, err := metadata(files["SKILL.md"])
	if err != nil {
		return store.SkillStatus{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	archive, err := zipFiles(files)
	if err != nil {
		return store.SkillStatus{}, err
	}
	sumID := stableID("upload-content", string(archive))
	item := store.SkillStatus{ID: stableID("upload:"+sumID, name), SourceLabel: "Upload", State: "provisional"}
	if _, err := m.save(ctx, item, files); err != nil {
		return store.SkillStatus{}, err
	}
	if err := m.reindex(ctx); err != nil {
		return store.SkillStatus{}, err
	}
	item, _, err = m.db.ExportSkill(ctx, item.ID)
	return item, err
}

func (m *Manager) SetState(ctx context.Context, id, state string) (store.SkillStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, err := m.db.SetSkillState(ctx, id, state)
	if err != nil {
		return store.SkillStatus{}, err
	}
	return item, m.reindex(ctx)
}
