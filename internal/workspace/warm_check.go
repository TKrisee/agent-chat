package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type checkWorkspace struct {
	Tree Worktree
	Next string
	Busy bool
}

// AcquireCheck lends an app-owned detached checkout at one exact candidate.
// The caller releases it only after confirming the check launcher has stopped.
func (m *Manager) AcquireCheck(ctx context.Context, project Project, candidate string, setup ...func(Worktree) error) (Worktree, func(bool) error, error) {
	if _, err := m.CommitTree(ctx, project, candidate); err != nil {
		return Worktree{}, nil, err
	}
	key := sha256.Sum256([]byte(project.CommonDir + "\x00" + project.Folder))
	record := filepath.Join(m.root, fmt.Sprintf("check-%x.json", key))
	m.checkMu.Lock()
	if m.checksInUse == nil {
		m.checksInUse = make(map[string]bool)
	}
	if m.checksInUse[record] {
		m.checkMu.Unlock()
		return Worktree{}, nil, fmt.Errorf("%w: integration check workspace is active", ErrPending)
	}
	m.checksInUse[record] = true
	m.checkMu.Unlock()
	unlock := func() {
		m.checkMu.Lock()
		delete(m.checksInUse, record)
		m.checkMu.Unlock()
	}
	transferred := false
	defer func() {
		if !transferred {
			unlock()
		}
	}()

	saved, err := readCheckWorkspace(record)
	if errors.Is(err, os.ErrNotExist) {
		tree, prepareErr := m.PrepareRecorded(ctx, project, candidate, func(tree Worktree) error {
			return saveCheckWorkspace(record, checkWorkspace{Tree: tree})
		})
		if prepareErr != nil {
			return Worktree{}, nil, prepareErr
		}
		saved = checkWorkspace{Tree: tree}
	} else if err != nil {
		return Worktree{}, nil, err
	} else if saved.Busy {
		return Worktree{}, nil, fmt.Errorf("%w: previous integration check shutdown was not confirmed", ErrPending)
	} else if saved.Tree.Project != project {
		return Worktree{}, nil, ErrUnsafe
	} else if err := m.refreshCheck(ctx, record, &saved, candidate); err != nil {
		return Worktree{}, nil, err
	}
	// Setup runs with the exclusive lease, but before authorizing a check
	// process. A failure is not a successful release and cannot leave an
	// unstarted process marked active. A retry revalidates the workspace.
	for _, configure := range setup {
		if err := configure(saved.Tree); err != nil {
			return Worktree{}, nil, err
		}
	}
	saved.Busy = true
	if err := saveCheckWorkspace(record, saved); err != nil {
		return Worktree{}, nil, err
	}
	var once sync.Once
	var releaseErr error
	release := func(settled bool) error {
		once.Do(func() {
			defer unlock()
			if settled {
				saved.Busy = false
				releaseErr = saveCheckWorkspace(record, saved)
			}
		})
		return releaseErr
	}
	transferred = true
	return saved.Tree, release, nil
}

func (m *Manager) refreshCheck(ctx context.Context, record string, saved *checkWorkspace, candidate string) error {
	tree := saved.Tree
	head, err := m.WorktreeHead(ctx, tree)
	if err != nil {
		return err
	}
	if head != tree.Base && head != saved.Next {
		return ErrStale
	}
	if err := m.checkAttributes(ctx, tree.Path, ""); err != nil {
		return err
	}
	if err := m.checkAttributes(ctx, tree.Project.Folder, candidate); err != nil {
		return err
	}
	if scratch, err := m.HasRuntimeScratch(ctx, tree); err != nil || scratch {
		return errors.Join(ErrPending, err)
	}

	saved.Next = candidate
	if err := saveCheckWorkspace(record, *saved); err != nil {
		return err
	}
	if err := m.cleanCheck(ctx, tree); err != nil {
		return err
	}
	if head != candidate {
		if _, err := m.line(ctx, tree.Path, "checkout", "--detach", "--no-overwrite-ignore", candidate); err != nil {
			return err
		}
	}
	actual, err := m.WorktreeHead(ctx, tree)
	if err != nil || actual != candidate {
		return errors.Join(ErrStale, err)
	}
	// Files that were ignored on the old commit may no longer be ignored.
	if err := m.cleanCheck(ctx, tree); err != nil {
		return err
	}
	saved.Tree.Base, saved.Next = candidate, ""
	return nil
}

func (m *Manager) cleanCheck(ctx context.Context, tree Worktree) error {
	statusFor := func() ([]byte, error) {
		return m.git(ctx, tree.Path, nil, "status", "--porcelain=v1", "--no-renames", "--untracked-files=all", "--ignored=matching", "-z")
	}
	status, err := statusFor()
	if err != nil {
		return err
	}
	restore := []string{"restore", "--source=HEAD", "--staged", "--worktree", "--"}
	for _, entry := range splitNUL(status) {
		if len(entry) < 4 || entry[2] != ' ' {
			return ErrUnsafe
		}
		if !strings.HasPrefix(entry, "?? ") && !strings.HasPrefix(entry, "!! ") {
			restore = append(restore, entry[3:])
		}
	}
	if len(restore) > 5 {
		// Restoring whole directories can unnecessarily change file mtimes.
		if _, err := m.line(ctx, tree.Path, restore...); err != nil {
			return err
		}
		status, err = statusFor()
		if err != nil {
			return err
		}
	}
	links, err := m.visibleWarmLinks(ctx, tree)
	if err != nil {
		return err
	}
	for {
		var output, rules []byte
		ignoredDirs := map[string]bool{}
		for _, entry := range splitNUL(status) {
			if len(entry) < 4 || entry[2] != ' ' {
				return ErrUnsafe
			}
			path := entry[3:]
			switch entry[:2] {
			case "??":
				if links[path] {
					continue
				}
				output = append(output, entry...)
				output = append(output, 0)
			case "!!":
				if dir, ok := strings.CutSuffix(path, "/"); ok {
					ignoredDirs[dir] = true
				}
			default:
				return fmt.Errorf("%w: integration check checkout could not be restored", ErrPending)
			}
			if strings.EqualFold(filepath.Base(path), ".gitignore") && !strings.HasSuffix(path, "/") {
				rules = append(rules, "?? "...)
				rules = append(rules, path...)
				rules = append(rules, 0)
			}
		}
		if len(rules) == 0 {
			return m.removeCheckOutput(ctx, tree, output, ignoredDirs)
		}
		// A check-created rule can hide itself and other leftovers. Ignore
		// directory entries are collapsed by Git, so rules inside a legitimate
		// ignored cache directory are neither examined nor removed.
		if err := m.removeCheckOutput(ctx, tree, rules, ignoredDirs); err != nil {
			return err
		}
		status, err = statusFor()
		if err != nil {
			return err
		}
	}
}

func readCheckWorkspace(path string) (checkWorkspace, error) {
	var record checkWorkspace
	info, err := os.Lstat(path)
	if err != nil {
		return record, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 32768 {
		return record, ErrUnsafe
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return record, err
	}
	err = json.Unmarshal(content, &record)
	return record, err
}

func saveCheckWorkspace(path string, record checkWorkspace) error {
	content, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), "check-journal-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(content)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
