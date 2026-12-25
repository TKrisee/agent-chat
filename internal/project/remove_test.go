package project

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

func TestEngineRemovalStopsTheRunningWorkerAndDeletesItsCopy(t *testing.T) {
	t.Parallel()
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	state.Delivery = nil
	state.Completed = map[string]partReceipt{}
	state.Attempts = make(map[string]workspace.Worktree)
	state.Allowance = 10
	e.cfg.WorkerLimit = 1
	e.slots = make(chan struct{}, 1)
	started := make(chan string, 1)
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": removalFixture(started)}}
	db := e.cfg.Store
	if err := e.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	ctx = runEngine(t, e)
	var attemptPath string
	select {
	case attemptPath = <-started:
	case <-ctx.Done():
		t.Fatal("fixture worker did not start")
	}
	for range 2 { // pressed twice
		if err := e.RemoveProject(ctx, state.ProjectID); err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	}
	waitFor(t, "the Shop to say what was removed", func() bool {
		messages, err := db.FilterMessages(t.Context(), store.ShopID, "", false, 0, 40)
		return err == nil && slices.ContainsFunc(messages, func(m store.Message) bool {
			return strings.Contains(m.Text, "Deleted the folder "+state.Repository.Folder+".")
		})
	})
	active, err := db.ProjectStates(ctx)
	if err != nil || len(active) != 0 {
		t.Fatalf("removed project remains schedulable: %v", err)
	}
	if _, err := os.Lstat(attemptPath); !os.IsNotExist(err) {
		t.Fatal("saved attempt remained after removal")
	}
	if _, err := os.Lstat(state.Repository.Folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("removal kept the folder Slop Machine created")
	}
}

func TestEngineRemovalQueuedBeforeRestartStillArchives(t *testing.T) {
	t.Parallel()
	e, state, filename := checkedDelivery(t)
	ctx := t.Context()
	state.Control = "stop"
	if err := e.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cfg.Store.QueueProjectRemoval(ctx, state.ProjectID, "persisted-removal"); err != nil {
		t.Fatal(err)
	}
	db, _ := restart(t, e, filename, state.ChannelID)
	runEngine(t, e)
	waitFor(t, "the restart to replay the committed removal", func() bool { return !projectKept(t, db, state.ProjectID) })
}

// removalFixture is a worker that saves unfinished work, sends its folder on
// started and runs until it is stopped.
func removalFixture(started chan<- string) scriptedRunner {
	return func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		if opts.Role != "worker" {
			return nil, errors.New("unexpected fixture role")
		}
		if err := os.WriteFile(filepath.Join(opts.CWD, "unfinished.txt"), []byte("preserved work\n"), 0600); err != nil {
			return nil, err
		}
		started <- opts.CWD
		<-ctx.Done()
		return nil, ctx.Err()
	}
}

// importedRemoval attaches an operator repository the way intake does and
// returns an engine whose project uses it. The operator also has their own
// branch, an ignored Library folder and one app milestone branch.
func importedRemoval(t *testing.T) (*Engine, *projectState, func(...string) string) {
	t.Helper()
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(root, "game")
	gittest.Repo(t, folder, gittest.Files{"scene.txt": "original\n", ".gitignore": "Library/\n"})
	git := func(args ...string) string {
		t.Helper()
		return gittest.Git(t, folder, args...)
	}
	git("branch", "operator-idea")
	ws, err := workspace.New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	repo := attachRepo(t, ws, folder)
	git("branch", "slop-machine/milestone-1")
	db, err := store.Open(filepath.Join(root, "state.sqlite3"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	source, err := db.Send(ctx, store.SendInput{ClientID: "removal-source", ChannelID: store.ShopID, Text: "Make the game"})
	if err != nil {
		t.Fatal(err)
	}
	project, channel, err := db.CreateProject(ctx, source.ID, store.ProjectInput{Name: "Game", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	plan, goal := initialPlan()
	state := &projectState{ProjectID: project.ID, ChannelID: channel.ID, Repository: repo,
		Plan: plan, Roadmap: []milestone{goal}, Members: []memberState{mainMember(repo, repo.InitialTip)},
		Completed: map[string]partReceipt{}, Attempts: map[string]workspace.Worktree{},
		BranchHistory: map[string][]milestoneBranchRecord{repo.CommonDir: {{Branch: workspace.MilestoneBranch{Name: "slop-machine/milestone-1", Candidate: git("rev-parse", "slop-machine/milestone-1")}}}}}
	e := &Engine{cfg: Config{Store: db, Workspaces: ws, ContextDir: root}}
	if err := e.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	// The operator's own work since import: a commit, an edit, a new file
	// and an ignored editor cache.
	gittest.Commit(t, folder, gittest.Files{"level.txt": "operator level\n"})
	gittest.Write(t, folder, "scene.txt", "edited\n")
	gittest.Write(t, folder, "notes.txt", "untracked\n")
	gittest.Write(t, folder, "Library/cache.bin", "ignored\n")
	return e, state, git
}

func removeNow(t *testing.T, e *Engine, s *projectState) error {
	t.Helper()
	message, err := e.cfg.Store.QueueProjectRemoval(t.Context(), s.ProjectID, "remove-"+rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	return e.handleRemoval(t.Context(), s, message)
}

// expectKept runs a Remove that must keep the project and say why in its
// chat.
func expectKept(t *testing.T, e *Engine, s *projectState, reason string) {
	t.Helper()
	if err := removeNow(t, e, s); err != nil {
		t.Fatal(err)
	}
	if !projectKept(t, e.cfg.Store, s.ProjectID) || !chatSays(t, e.cfg.Store, s, "Slop Machine did not remove the project") || !chatSays(t, e.cfg.Store, s, reason) {
		t.Fatalf("the project was removed, or its chat doesn't say %q", reason)
	}
	if pending, err := e.cfg.Store.ProjectRemovalPending(t.Context(), s.ProjectID); err != nil || pending {
		t.Fatalf("the refused removal is still queued: %v", err)
	}
}

func TestRemoveImportedProjectRestoresFolderAndSavesBackup(t *testing.T) {
	t.Parallel()
	e, s, git := importedRemoval(t)
	integration := strings.TrimPrefix(s.Repository.IntegrationRef, "refs/heads/")
	if git("branch", "--list", integration) == "" {
		t.Fatal("import did not create the app's integration branch")
	}
	copy, err := e.cfg.Workspaces.PrepareWork(t.Context(), []workspace.Checkout{{Project: s.Repository, Commit: s.Repository.InitialTip}})
	if err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, copy.Path, "copy.txt", "unsaved in a copy\n")
	if err := removeNow(t, e, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(copy.Path); !os.IsNotExist(err) {
		t.Fatalf("removal kept Slop Machine's copy: %v", err)
	}
	if got := git("show", "refs/agentchat/archives/"+s.ProjectID+"/"+filepath.Base(filepath.Dir(copy.Path))+":copy.txt"); got != "unsaved in a copy" {
		t.Fatalf("the copy's unsaved work was not saved on an archive ref: %q", got)
	}
	folder, backup := s.Repository.Folder, store.RemoveBackupBranch(s.ProjectID)
	if git("rev-parse", "HEAD") != s.Repository.InitialTip || git("symbolic-ref", "--short", "HEAD") != "main" {
		t.Fatal("folder is not back on main at the import commit")
	}
	if status := git("status", "--porcelain"); status != " M scene.txt\n?? notes.txt" {
		t.Fatalf("only the files that weren't committed belong in the folder: %q", status)
	}
	if data, err := os.ReadFile(filepath.Join(folder, "Library", "cache.bin")); err != nil || string(data) != "ignored\n" {
		t.Fatal("removal touched an ignored file")
	}
	for path, want := range map[string]string{"level.txt": "operator level", "scene.txt": "edited", "notes.txt": "untracked"} {
		if got := git("show", backup+":"+path); got != want {
			t.Fatalf("backup %s = %q, want %q", path, got, want)
		}
	}
	if git("branch", "--list", "slop-machine/milestone-1") != "" || git("branch", "--list", "operator-idea") == "" {
		t.Fatal("removal must delete the app's branch and keep the operator's")
	}
	if git("branch", "--list", integration) != "" {
		t.Fatal("removal left the app's integration branch")
	}
	if list := git("worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Fatalf("Git still lists Slop Machine's copies: %s", list)
	}
	expectShopMessage(t, e.cfg.Store, "Put "+folder+" back to the version from when you added it. What you had there is saved on the branch "+backup)
}

// The project's commits go with the project, so an edit on top of one can't
// stay in the folder. The message names it, and it is on the backup branch.
func TestRemoveNamesTheUncommittedFilesThatCannotStay(t *testing.T) {
	t.Parallel()
	e, s, git := importedRemoval(t)
	folder, backup := s.Repository.Folder, store.RemoveBackupBranch(s.ProjectID)
	gittest.Commit(t, folder, gittest.Files{"scene.txt": "from the project\n", "new.txt": "from the project\n"})
	gittest.Write(t, folder, "scene.txt", "edited on top\n")
	gittest.Write(t, folder, "new.txt", "edited on top\n")
	if err := removeNow(t, e, s); err != nil {
		t.Fatal(err)
	}
	if status := git("status", "--porcelain"); status != "?? notes.txt" {
		t.Fatalf("the folder has more than the file that can stay: %q", status)
	}
	if git("show", backup+":scene.txt") != "edited on top" || git("show", backup+":new.txt") != "edited on top" {
		t.Fatal("the edits aren't on the backup branch")
	}
	expectShopMessage(t, e.cfg.Store, "The files you hadn't committed are still in "+folder+", except the ones the project changed too. Those are on the branch "+backup+": new.txt, scene.txt.")
}

func TestRemoveSavesTheImportBranchWhenAnotherBranchIsCheckedOut(t *testing.T) {
	t.Parallel()
	e, s, git := importedRemoval(t)
	mainTip := git("rev-parse", "main")
	git("stash", "--include-untracked")
	git("switch", "--quiet", "-c", "dev", s.Repository.InitialTip)
	if err := removeNow(t, e, s); err != nil {
		t.Fatal(err)
	}
	backup := store.RemoveBackupBranch(s.ProjectID)
	if git("rev-parse", "main") != s.Repository.InitialTip || git("symbolic-ref", "--short", "HEAD") != "main" {
		t.Fatal("folder is not back on main at the import commit")
	}
	if git("merge-base", "--is-ancestor", mainTip, backup) != "" || git("show", mainTip+":level.txt") != "operator level" {
		t.Fatalf("the operator's commits on main are not on %s", backup)
	}
	if git("branch", "--list", "dev") == "" {
		t.Fatal("removal deleted the operator's own branch")
	}
}

func TestRemoveKeepsAFolderThatIsNoLongerTheCreatedOne(t *testing.T) {
	t.Parallel()
	e, s, _ := checkedDelivery(t)
	folder := s.Repository.Folder
	if err := os.Rename(folder, folder+"-moved"); err != nil {
		t.Fatal(err)
	}
	gittest.Repo(t, folder, gittest.Files{"readme.txt": "The operator's own repository\n"})
	if err := removeNow(t, e, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(folder); err != nil {
		t.Fatal("removal deleted a folder that is no longer the one Slop Machine created")
	}
	expectShopMessage(t, e.cfg.Store, "Kept the folder "+folder+" because it is no longer the folder Slop Machine created.")
}

func TestRemoveRefusesFolderAnotherProjectUses(t *testing.T) {
	t.Parallel()
	e, s, git := importedRemoval(t)
	ctx := t.Context()
	other, channel, err := e.cfg.Store.CreateProject(ctx, "", store.ProjectInput{Name: "Other", Folder: filepath.Join(t.TempDir(), "other")})
	if err != nil {
		t.Fatal(err)
	}
	shared := &projectState{ProjectID: other.ID, ChannelID: channel.ID, Repository: s.Repository,
		Members: []memberState{mainMember(s.Repository, "")}, Done: true}
	if err := e.save(ctx, shared); err != nil {
		t.Fatal(err)
	}
	head := git("rev-parse", "HEAD")
	expectKept(t, e, s, "the project Other is in its folder too")
	if git("rev-parse", "HEAD") != head || git("status", "--porcelain") == "" {
		t.Fatal("refused removal changed the folder")
	}
}

func TestRemoveKeepsAnAppBranchThatMoved(t *testing.T) {
	t.Parallel()
	e, s, git := importedRemoval(t)
	git("branch", "--force", "slop-machine/milestone-1", "main") // now holds the operator's level commit
	tip := git("rev-parse", "main")
	if err := removeNow(t, e, s); err != nil {
		t.Fatal(err)
	}
	if git("rev-parse", "slop-machine/milestone-1") != tip {
		t.Fatal("removal deleted a branch with the operator's commit")
	}
	expectShopMessage(t, e.cfg.Store, "Kept the branch slop-machine/milestone-1 because it has commits Slop Machine didn't make")
}

// addProjectInside registers another active project in a folder inside folder.
func addProjectInside(t *testing.T, e *Engine, folder string) {
	t.Helper()
	inner := filepath.Join(folder, "inner")
	other, channel, err := e.cfg.Store.CreateProject(t.Context(), "", store.ProjectInput{Name: "Other", Folder: inner})
	if err != nil {
		t.Fatal(err)
	}
	repo := workspace.Project{Folder: inner}
	if err := e.save(t.Context(), &projectState{ProjectID: other.ID, ChannelID: channel.ID, Repository: repo,
		Members: []memberState{mainMember(repo, "")}, Done: true}); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveRefusesCreatedFolderWithAnotherProjectInside(t *testing.T) {
	t.Parallel()
	e, s, _ := checkedDelivery(t)
	folder := s.Repository.Folder
	addProjectInside(t, e, folder)
	expectKept(t, e, s, "the project Other is in its folder too")
	if _, err := os.Stat(folder); err != nil {
		t.Fatal("refused removal deleted the folder")
	}
}

func expectShopMessage(t *testing.T, db *store.Store, text string) {
	t.Helper()
	messages, err := db.FilterMessages(t.Context(), store.ShopID, "", false, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if strings.Contains(m.Text, text) {
			return
		}
	}
	t.Fatalf("no Shop message says %q", text)
}

func TestRemoveKeepsFilesIgnoredByARuleAddedAfterImport(t *testing.T) {
	t.Parallel()
	e, s, git := importedRemoval(t)
	folder := s.Repository.Folder
	gittest.Commit(t, folder, gittest.Files{".gitignore": "Library/\n.env\n"})
	gittest.Write(t, folder, ".env", "TOKEN=local\n")
	if err := removeNow(t, e, s); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(folder, ".env")); err != nil || string(data) != "TOKEN=local\n" {
		t.Fatalf("removal deleted a file the operator ignores: %q %v", data, err)
	}
	if git("rev-parse", "HEAD") != s.Repository.InitialTip || git("show", "HEAD:.gitignore") != "Library/" {
		t.Fatal("folder is not back at the import commit")
	}
}

func projectKept(t *testing.T, db *store.Store, projectID string) bool {
	t.Helper()
	names, err := db.ProjectNames(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, kept := names[projectID]
	return kept
}

// A Remove stopped halfway runs again: Git shows each step that is done
// already, the backup branch is reused, and nothing saved is lost.
func TestRemoveRunsAgainAfterStoppingHalfway(t *testing.T) {
	t.Parallel()
	for name, stopped := range map[string][]string{
		"after the backup branch was made": {"switch --quiet -c BACKUP"},
		"after saving, before the reset":   {"switch --quiet -c BACKUP", "add -A", "commit --quiet -m SAVED", "switch --quiet main"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, s, git := importedRemoval(t)
			backup := store.RemoveBackupBranch(s.ProjectID)
			for _, step := range stopped {
				args := strings.Fields(strings.ReplaceAll(step, "BACKUP", backup))
				if args[len(args)-1] == "SAVED" {
					args[len(args)-1] = "Saved by Slop Machine before removing the project"
				}
				git(args...)
			}
			if err := removeNow(t, e, s); err != nil {
				t.Fatal(err)
			}
			if projectKept(t, e.cfg.Store, s.ProjectID) {
				t.Fatal("the project is still in the app")
			}
			if git("rev-parse", "HEAD") != s.Repository.InitialTip || git("symbolic-ref", "--short", "HEAD") != "main" || git("status", "--porcelain") != " M scene.txt\n?? notes.txt" {
				t.Fatal("folder is not back on main at the import commit with the files that weren't committed")
			}
			for path, want := range map[string]string{"level.txt": "operator level", "scene.txt": "edited", "notes.txt": "untracked"} {
				if got := git("show", backup+":"+path); got != want {
					t.Fatalf("backup %s = %q, want %q", path, got, want)
				}
			}
		})
	}
}

// When Git can't put the folder back, the project stays with Git's reason in
// its chat and the operator's files as they were, and Remove works once
// that is fixed.
func TestRemoveKeepsTheProjectWhenGitCannotPutTheFolderBack(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// block makes Git refuse; it returns what Git's refusal names and
		// the fix the chat asks for.
		block      func(t *testing.T, folder string, git func(...string) string) (string, func())
		file, body string // the operator's file the refusal must not touch
	}{
		{name: "main is open in another worktree", file: "notes.txt", body: "untracked\n",
			block: func(_ *testing.T, folder string, git func(...string) string) (string, func()) {
				// The operator works on another branch, so Git won't switch
				// the folder back to main.
				other := filepath.Join(filepath.Dir(folder), "other")
				git("switch", "--quiet", "-c", "dev")
				git("worktree", "add", "--quiet", other, "main")
				return other, func() { git("worktree", "remove", other) }
			}},
		{name: "a file the import tracks is ignored now", file: "scene.txt", body: "edited\n",
			block: func(t *testing.T, folder string, git func(...string) string) (string, func()) {
				git("rm", "--quiet", "--cached", "scene.txt")
				gittest.Write(t, folder, ".gitignore", "Library/\nscene.txt\n")
				return "\tscene.txt", func() {
					if err := os.Rename(filepath.Join(folder, "scene.txt"), filepath.Join(folder, "moved.txt")); err != nil {
						t.Fatal(err)
					}
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e, s, git := importedRemoval(t)
			named, fix := c.block(t, s.Repository.Folder, git)
			expectKept(t, e, s, named)
			if got, err := os.ReadFile(filepath.Join(s.Repository.Folder, c.file)); err != nil || string(got) != c.body {
				t.Fatalf("the operator's %s changed although Remove stopped: %q %v", c.file, got, err)
			}
			fix()
			if err := removeNow(t, e, s); err != nil {
				t.Fatal(err)
			}
			if projectKept(t, e.cfg.Store, s.ProjectID) || git("rev-parse", "HEAD") != s.Repository.InitialTip || git("symbolic-ref", "--short", "HEAD") != "main" {
				t.Fatal("Remove pressed again didn't finish")
			}
			if got := git("show", store.RemoveBackupBranch(s.ProjectID)+":notes.txt"); got != "untracked" {
				t.Fatalf("backup notes.txt = %q", got)
			}
			if !strings.Contains(git("status", "--porcelain"), "?? notes.txt") {
				t.Fatal("the file saved by the first press isn't in the folder")
			}
		})
	}
}

// A created folder the OS won't fully delete keeps the project, so Remove
// can be pressed again.
func TestRemoveKeepsTheProjectWhenItsFolderCannotBeDeleted(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("a read-only folder still allows deleting on Windows")
	}
	e, s, _ := checkedDelivery(t)
	locked := filepath.Join(s.Repository.Folder, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "inside"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
	expectKept(t, e, s, "Could not delete all of the folder")
	if err := os.Chmod(locked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := removeNow(t, e, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Repository.Folder); !errors.Is(err, os.ErrNotExist) || projectKept(t, e.cfg.Store, s.ProjectID) {
		t.Fatal("Remove pressed again didn't delete the folder and the project")
	}
}
