package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func (e *Engine) runWorkerHostCheck(ctx context.Context, s *projectState, part partSpec, attempt workspace.Worktree, number int, configFolders []workspace.WarmFolder) (exactTree string, result checks.Result, runErr error) {
	recipe := ""
	if part.Prepare != nil {
		switch *part.Prepare {
		case "npm-install", "npm-ci":
			// A lock generated during worker preparation is now a frozen input.
			recipe = "npm-ci"
		case "go-mod-download":
			recipe = *part.Prepare
		default:
			return "", result, errors.New("unapproved preparation for the app-run check")
		}
	}
	if recipe == "npm-ci" {
		filtered := make([]workspace.WarmFolder, 0, len(configFolders))
		for _, folder := range configFolders {
			if folder.Path == "node_modules" {
				// The fixed sandboxed recipe supplies this disposable directory.
				continue
			}
			name := strings.ToLower(folder.Path)
			if name == "node_modules" || strings.HasPrefix(name, "node_modules/") {
				return "", result, fmt.Errorf("warm folder %q overlaps node_modules supplied by npm-ci", folder.Path)
			}
			filtered = append(filtered, folder)
		}
		configFolders = filtered
	}
	revision := s.Plan.Revision
	key := fmt.Sprintf("%d:%s:%d", revision, part.ID, number)
	authorized := e.outsideCheckAuthorization(s.RequesterID, s.ProjectID)
	fence := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		idx := slices.IndexFunc(s.Plan.Parts, func(candidate partSpec) bool {
			return candidate.ID == part.ID && candidate.Folder == part.Folder && candidate.Check == part.Check
		})
		valid := s.Plan.Revision == revision && idx >= 0 && s.Attempts[part.ID].Path == attempt.Path &&
			s.Attempts[part.ID].Identity == attempt.Identity &&
			!s.WaveUpdate.cancels(part.ID) && s.Quarantine == ""
		s.mu.Unlock()
		if !valid {
			return errors.New("the planned check no longer belongs to the active worker attempt")
		}
		return authorized(ctx)
	}
	if err := fence(ctx); err != nil {
		return "", result, err
	}
	commit, _, err := e.cfg.Workspaces.SnapshotCommit(ctx, attempt)
	if err != nil {
		return "", result, err
	}
	exactTree, err = e.cfg.Workspaces.CommitTree(ctx, attempt.Project, commit)
	if err != nil {
		return "", result, err
	}
	inputs := []workspace.CompositeMember{{Project: attempt.Project, Base: commit}}
	selected := 0
	if attempt.Composite != "" {
		active, ok := s.ActiveComposites[part.ID]
		if !ok || active.Root != attempt.Composite {
			return "", result, workspace.ErrStale
		}
		selected = -1
		inputs = make([]workspace.CompositeMember, len(active.Members))
		for i, member := range active.Members {
			inputs[i] = workspace.CompositeMember{Project: member.Project, Base: member.Base}
			if member.Path == attempt.Path {
				selected = i
				inputs[i].Base = commit
			}
		}
		if selected < 0 {
			return "", result, workspace.ErrStale
		}
	}
	frozen, err := e.cfg.Workspaces.PrepareComposite(ctx, inputs, func(pending workspace.Composite) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.WorkerHostScratch == nil {
			s.WorkerHostScratch = make(map[string]workspace.Composite)
		}
		if _, exists := s.WorkerHostScratch[key]; exists {
			return errors.New("an earlier app-run check still needs cleanup")
		}
		s.WorkerHostScratch[key] = pending
		if err := e.saveLocked(ctx, s, ""); err != nil {
			delete(s.WorkerHostScratch, key)
			return err
		}
		return nil
	})
	if err != nil {
		if frozen.Root != "" {
			if _, statErr := os.Lstat(frozen.Root); os.IsNotExist(statErr) {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				s.mu.Lock()
				delete(s.WorkerHostScratch, key)
				err = errors.Join(err, e.saveLocked(cleanup, s, ""))
				s.mu.Unlock()
			}
		}
		return "", result, err
	}
	target := frozen.Members[selected]
	settledExecution := true
	defer func() {
		if !settledExecution {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
		for i := range frozen.Members {
			frozen.Members[i].SettledHead = frozen.Members[i].Base
			frozen.Members[i].SettledCheck = true
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.WorkerHostScratch, key)
		s.CompositeCleanup = append(s.CompositeCleanup, frozen)
		if err := e.saveLocked(cleanup, s, ""); err != nil {
			runErr = errors.Join(runErr, err)
			return
		}
		if err := e.cfg.Workspaces.RemoveComposite(cleanup, frozen); err != nil {
			runErr = errors.Join(runErr, err)
			return
		}
		s.CompositeCleanup = s.CompositeCleanup[:len(s.CompositeCleanup)-1]
		runErr = errors.Join(runErr, e.saveLocked(cleanup, s, ""))
	}()
	outside, err := e.cfg.Workspaces.OutsideLinks(ctx, frozen)
	if err != nil {
		return "", result, err
	}
	if len(outside) > 0 {
		return "", result, errors.New("the check checkout contains a link outside the selected project folders")
	}
	if _, err := e.cfg.Workspaces.PrepareWarmInputs(ctx, target, configFolders, false); err != nil {
		return "", result, err
	}
	var roots []string
	for i, member := range frozen.Members {
		if i != selected {
			roots = append(roots, member.Path)
		}
	}
	verify := func(ctx context.Context) error {
		for _, member := range frozen.Members {
			head, err := e.cfg.Workspaces.WorktreeHead(ctx, member)
			if err != nil || head != member.Base {
				return errors.Join(err, errors.New("the app check's frozen checkout moved"))
			}
			expected, treeErr := e.cfg.Workspaces.CommitTree(ctx, member.Project, member.Base)
			actual, snapshotErr := e.cfg.Workspaces.ProspectiveTree(ctx, member)
			if treeErr != nil || snapshotErr != nil || actual != expected {
				return errors.Join(treeErr, snapshotErr, errors.New("the check changed its frozen tracked inputs"))
			}
		}
		return nil
	}
	request := checks.Request{
		Worktree: target.Path, TreeID: exactTree, Command: part.Check.Command,
		Timeout: time.Duration(part.Check.Timeout) * time.Second, Warm: true,
		ChecksOutsideSandbox: true, OutsideAuthorization: fence, OutsideVerify: verify, OutsidePrepare: recipe, CompositeReadRoots: roots,
	}
	result, err = e.cfg.Checks.Run(ctx, request)
	if err != nil {
		// A runner error may mean normal-access process termination is unknown.
		settledExecution = !result.OutsideSandbox
		return "", result, err
	}
	if result.TreeID != request.TreeID || result.Command != request.Command || !result.OutsideSandbox ||
		(result.Passed && (result.ExitCode == nil || *result.ExitCode != 0)) {
		return "", result, errors.New("the app check did not confirm the requested host execution")
	}
	if err := fence(ctx); err != nil {
		return "", result, err
	}
	if err := verify(ctx); err != nil {
		return "", result, err
	}
	observed, err := e.cfg.Workspaces.ProspectiveTree(ctx, attempt)
	if err != nil || observed != exactTree {
		return "", result, errors.Join(err, errors.New("the worker checkout changed during the app check"))
	}
	return exactTree, result, nil
}
