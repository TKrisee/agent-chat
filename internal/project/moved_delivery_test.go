package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

func operatorCommit(t *testing.T, folder, file string) {
	t.Helper()
	gittest.Commit(t, folder, gittest.Files{file: "operator\n"})
}

// partFolders gives each finished part its check runs in again, the ones no
// other part depends on, its folder.
func partFolders(t *testing.T, e *Engine, s *projectState) {
	t.Helper()
	if s.Attempts == nil {
		s.Attempts = map[string]workspace.Worktree{}
	}
	if s.Completed == nil {
		s.Completed = map[string]partReceipt{}
	}
	for _, part := range s.Plan.sinks() {
		receipt := s.Completed[part.ID]
		var err error
		if receipt.Attempt, err = e.preparePartAttempt(t.Context(), s, part); err != nil {
			t.Fatal(err)
		}
		receipt.ID = part.ID
		s.Completed[part.ID] = receipt
		delete(s.Attempts, part.ID)
	}
}

// prepareFolders prepares the milestone's candidates in every changed
// folder, already reviewed.
func prepareFolders(t *testing.T, e *Engine, s *projectState, review leadTurn) {
	t.Helper()
	partFolders(t, e, s)
	s.Delivery = nil
	if err := e.prepareDelivery(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	s.Delivery.Review = review
}

func expectDelivered(t *testing.T, folder string, files ...string) {
	t.Helper()
	for _, file := range files {
		if _, err := os.Stat(filepath.Join(folder, file)); err != nil {
			t.Fatalf("%s is not in %s: %v", file, folder, err)
		}
	}
}

// twoFolderDelivery is a checked, reviewed milestone that changes two
// folders, neither delivered yet.
func twoFolderDelivery(t *testing.T) (*Engine, *projectState, workspace.Project) {
	t.Helper()
	e, s, _ := checkedDelivery(t)
	second, err := e.cfg.Workspaces.Create(t.Context(), filepath.Join(filepath.Dir(s.Repository.Folder), "package"))
	if err != nil {
		t.Fatal(err)
	}
	integrateFiles(t, e.cfg.Workspaces, second, gittest.Files{"part.txt": "milestone\n"})
	withPackage(t, e, s, second)
	return e, s, second
}

// withPackage makes second the milestone's "package" folder, where its tests
// part works, and prepares every changed folder's candidate, already
// reviewed.
func withPackage(t *testing.T, e *Engine, s *projectState, second workspace.Project) {
	t.Helper()
	s.Members = []memberState{
		{ID: store.MainFolderID, Name: "app", Repository: s.Repository, Anchor: s.Members[0].Anchor},
		{ID: "package", Name: "package", Repository: second, Anchor: second.InitialTip},
	}
	s.Plan.Parts[0].Folder, s.Plan.Parts[1].Folder = store.MainFolderID, "package"
	prepareFolders(t, e, s, s.Delivery.Review)
	e.cfg.Checks = multiDeliveryCheckFixture{run: func(checks.Request) {}}
}

// The operator's branches moved after the check: the milestone is re-applied
// onto the new tips, checked again and delivered.
func TestMovedBranchesReapplyEveryFolder(t *testing.T) {
	t.Parallel()
	e, s, second := twoFolderDelivery(t)
	var rechecks int
	e.cfg.Checks = multiDeliveryCheckFixture{run: func(checks.Request) { rechecks++ }}
	operatorCommit(t, s.Repository.Folder, "operator.txt")
	operatorCommit(t, second.Folder, "operator.txt")
	if err := e.execute(t.Context(), s); err != nil || !s.Done {
		t.Fatalf("moved folders were not re-applied and delivered: done=%v err=%v", s.Done, err)
	}
	// Each part nothing else depends on is checked again on the new files.
	if rechecks != 2 {
		t.Fatalf("the re-applied milestone ran %d checks, want 2", rechecks)
	}
	expectDelivered(t, s.Repository.Folder, "operator.txt", "result.txt")
	expectDelivered(t, second.Folder, "operator.txt", "part.txt")
}

// When a part starts over, so does each part that built on it, also in
// another folder: its check passed on work that is gone. What it had combined
// goes too, or its next run would find nothing to change.
func TestPartsThatBuiltOnAReopenedPartStartOver(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, second := twoFolderDelivery(t)
	main, middle := s.Plan.Parts[0], s.Plan.Parts[1]
	middle.Dependencies = []string{main.ID}
	before, after := middle, middle
	before.ID, before.Dependencies = "p-before", nil
	after.ID, after.Dependencies = "p-after", nil
	s.Plan.Parts = []partSpec{main, before, middle, after}
	s.Completed = map[string]partReceipt{}
	done := func(id string, repo workspace.Project, base, commit string) string {
		s.Completed[id] = partReceipt{ID: id, Integration: workspace.Integration{Worktree: workspace.Worktree{Project: repo, Base: base}, Commit: commit}}
		return commit
	}
	tip := func(repo workspace.Project) string {
		commit, err := e.cfg.Workspaces.InternalTip(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		return commit
	}
	done(main.ID, s.Repository, s.Members[0].Anchor, tip(s.Repository))
	under := done(before.ID, second, second.InitialTip, tip(second)) // part.txt
	under = done(middle.ID, second, under, integrateFiles(t, e.cfg.Workspaces, second, gittest.Files{"middle.txt": "old\n"}))
	done(after.ID, second, under, integrateFiles(t, e.cfg.Workspaces, second, gittest.Files{"after.txt": "kept\n"}))
	prepareFolders(t, e, s, s.Delivery.Review)
	operatorCommit(t, s.Repository.Folder, "result.txt")
	var failure *workFailure
	if err := e.deliver(ctx, s); !errors.As(err, &failure) || len(s.Completed) != 2 {
		t.Fatalf("%d parts still count as done: %v", len(s.Completed), err)
	}
	if err := e.syncIntegration(ctx, s); err != nil {
		t.Fatal(err)
	}
	if files := gittest.Git(t, second.Folder, "diff", "--name-only", second.InitialTip, tip(second)); files != "after.txt\npart.txt" {
		t.Fatalf("the finished parts' files are %q, want theirs alone", files)
	}
}

// Git can't re-apply one folder's work onto the operator's moved branch: as
// in a one-folder project, that folder restarts on the moved branch and the
// failure goes to the Lead instead of holding the delivery.
func TestReapplyConflictInOneOfSeveralFoldersGoesToTheLead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, second := twoFolderDelivery(t)
	operatorCommit(t, second.Folder, "part.txt")
	moved := gittest.Git(t, second.Folder, "rev-parse", "HEAD")
	err := e.deliver(ctx, s)
	var failure *workFailure
	var conflict *workspace.ConflictError
	if !errors.As(err, &failure) || !errors.As(err, &conflict) {
		t.Fatalf("a re-apply conflict should be work for the Lead, got %v", err)
	}
	if s.Delivery != nil {
		t.Fatal("the conflicted delivery should be dropped, not held")
	}
	tip, err := e.cfg.Workspaces.InternalTip(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if s.Members[1].Anchor != moved || tip != moved {
		t.Fatalf("the folder should restart on the moved branch %s: anchor %s, private tip %s", moved, s.Members[1].Anchor, tip)
	}
	if _, err := os.Stat(filepath.Join(s.Repository.Folder, "result.txt")); !os.IsNotExist(err) {
		t.Fatalf("the other folder changed although the delivery restarted: %v", err)
	}
}

// Git's dry run in the second folder refuses: neither folder changes while
// the Lead asks about the blocking file, and once the operator throws it
// away both folders are delivered.
func TestSeveralFoldersDeliverAllOrNone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, second := twoFolderDelivery(t)
	s.Allowance = 20
	withChangesLead(t, e, func(byPath map[string]string) operatorChangesTurn {
		question := "Is part.txt yours?"
		return operatorChangesTurn{Commit: []string{}, Ask: []string{byPath["package/part.txt"]}, CommitMessage: "Add part", Question: &question}
	})
	blocking := filepath.Join(second.Folder, "part.txt")
	if err := os.WriteFile(blocking, []byte("operator's own file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.execute(ctx, s); err != nil {
		t.Fatal(err)
	}
	cards := openCards(t, e, s)
	if s.Done || len(cards) != 1 || cards[0].Card.QuestionCard.Assumption != "Files: package/part.txt" {
		t.Fatalf("a refused folder should hold the whole delivery behind the one question: done=%v cards=%+v", s.Done, cards)
	}
	if _, err := os.Stat(filepath.Join(s.Repository.Folder, "result.txt")); !os.IsNotExist(err) {
		t.Fatalf("the first folder changed although the second refused: %v", err)
	}
	answerCard(t, e, s, cards[0], "reset")
	if err := e.execute(ctx, s); err != nil || !s.Done {
		t.Fatalf("throwing the file away did not deliver both folders: done=%v err=%v", s.Done, err)
	}
	expectDelivered(t, s.Repository.Folder, "result.txt")
	expectDelivered(t, second.Folder, "part.txt")
}

// submoduleFolder attaches an operator folder whose child "art" is a Git
// submodule, with the milestone's art/new.txt on the private integration tip.
func submoduleFolder(t *testing.T, git *workspace.Manager, parent string) (workspace.Project, string) {
	t.Helper()
	gittest.SubmoduleParent(t, parent, "art")
	project := attachRepo(t, git, parent)
	integrateFiles(t, git, project, gittest.Files{"art/new.txt": "milestone\n"}, "art")
	return project, filepath.Join(parent, "art")
}

// Only a submodule child's branch moved in one of several folders: Git
// re-applies the child's work onto it, the parent pointer follows, every
// folder is delivered, and the next milestone starts from what was delivered.
func TestMovedSubmoduleChildReappliesInMultiFolderDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	git, review := e.cfg.Workspaces, s.Delivery.Review
	parent := filepath.Join(filepath.Dir(s.Repository.Folder), "package")
	second, child := submoduleFolder(t, git, parent)
	withPackage(t, e, s, second)
	operatorCommit(t, child, "operator.txt")
	moved := gittest.Git(t, child, "rev-parse", "HEAD")
	if err := e.execute(ctx, s); err != nil || !s.Done {
		t.Fatalf("moved child was not re-applied and delivered: done=%v err=%v", s.Done, err)
	}
	expectDelivered(t, s.Repository.Folder, "result.txt")
	expectDelivered(t, child, "operator.txt", "new.txt")
	if gittest.Git(t, parent, "rev-parse", "HEAD:art") != gittest.Git(t, child, "rev-parse", "HEAD") || gittest.Git(t, child, "rev-parse", "HEAD^") != moved {
		t.Fatal("parent pointer does not name the child's work re-applied onto its moved branch")
	}
	// The next milestone starts from what was delivered: the re-applied
	// child, which is on the child's branch and needs no pin.
	if tip, err := git.InternalTip(ctx, second); err != nil || tip != s.Members[1].Anchor || tip != gittest.Git(t, parent, "rev-parse", "HEAD") {
		t.Fatalf("next milestone's base %s is not the delivered parent commit (internal %s, %v)", s.Members[1].Anchor, tip, err)
	}
	if base := gittest.Git(t, parent, "rev-parse", s.Members[1].Anchor+":art"); base != gittest.Git(t, child, "rev-parse", "HEAD") {
		t.Fatalf("next milestone's child base %s is not the delivered child commit", base)
	}
	if pin := gittest.Git(t, child, "for-each-ref", "--format=%(objectname)", "refs/agentchat/submodules/"); pin != gittest.Git(t, child, "rev-parse", "HEAD") {
		t.Fatalf("the child pin %q is not the delivered child commit", pin)
	}
	next, err := git.PrepareWork(ctx, []workspace.Checkout{{Project: second, Commit: s.Members[1].Anchor, Submodules: []string{"art"}}})
	if err != nil {
		t.Fatalf("next milestone's base does not resolve: %v", err)
	}
	expectDelivered(t, filepath.Join(next.Path, "art"), "new.txt", "operator.txt")

	// A second milestone changes the child again and is delivered without
	// Git seeing the child as changed since its work began.
	integrateFiles(t, git, second, gittest.Files{"art/second.txt": "milestone\n"}, "art")
	s.Done = false
	prepareFolders(t, e, s, review)
	if err := e.execute(ctx, s); err != nil || !s.Done {
		t.Fatalf("the next milestone was not delivered: done=%v err=%v", s.Done, err)
	}
	expectDelivered(t, child, "operator.txt", "new.txt", "second.txt")
	if gittest.Git(t, parent, "rev-parse", "HEAD:art") != gittest.Git(t, child, "rev-parse", "HEAD") {
		t.Fatal("parent pointer does not name the next milestone's child commit")
	}
}

// A one-part milestone whose operator branch moved
// is rechecked exactly as its worker checked it: the part's own command with
// the part's submodules in place, then delivered.
func TestMovedOnePartMilestoneRechecksWithThePartsOwnCheck(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	git := e.cfg.Workspaces
	repo, child := submoduleFolder(t, git, filepath.Join(filepath.Dir(s.Repository.Folder), "game"))
	tip, err := git.InternalTip(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := git.PrepareDelivery(ctx, repo, repo.InitialTip, tip, s.Plan.Milestone.Title, nil)
	if err != nil {
		t.Fatal(err)
	}
	source, err := e.cfg.Store.Send(ctx, store.SendInput{ClientID: "game", ChannelID: store.ShopID, Text: "Build a game"})
	if err != nil {
		t.Fatal(err)
	}
	project, channel, err := e.cfg.Store.CreateProject(ctx, source.ID, store.ProjectInput{Name: "Game", Folder: repo.Folder})
	if err != nil {
		t.Fatal(err)
	}
	s.ProjectID, s.ChannelID, s.Repository, s.Members = project.ID, channel.ID, repo, []memberState{mainMember(repo, repo.InitialTip)}
	s.Plan.Parts = s.Plan.Parts[:1]
	part := &s.Plan.Parts[0]
	part.Narrow, part.Submodules = false, []string{"art"}
	part.Check = checkSpec{Command: "go test ./art/...", Timeout: 30}
	s.Completed = map[string]partReceipt{part.ID: {
		Check: checks.Result{Passed: true, TreeID: tip, Command: part.Check.Command}, Integration: workspace.Integration{Commit: tip}}}
	partFolders(t, e, s)
	*candidateOf(s) = candidate
	s.Delivery.Check = &checks.Result{Passed: true, TreeID: candidate.Candidate, Command: part.Check.Command}
	var ran []string
	e.cfg.Checks = multiDeliveryCheckFixture{run: func(request checks.Request) {
		if _, err := os.Stat(filepath.Join(request.Worktree, "art", "new.txt")); err != nil {
			t.Errorf("the recheck ran without the part's submodule: %v", err)
		}
		ran = append(ran, request.Command)
	}}
	operatorCommit(t, repo.Folder, "operator.txt")
	if err := e.execute(ctx, s); err != nil || !s.Done {
		t.Fatalf("moved one-part milestone was not rechecked and delivered: done=%v err=%v", s.Done, err)
	}
	if len(ran) != 1 || ran[0] != part.Check.Command {
		t.Fatalf("recheck ran %q, want the part's own check once", ran)
	}
	expectDelivered(t, repo.Folder, "operator.txt")
	expectDelivered(t, child, "new.txt")
	if gittest.Git(t, repo.Folder, "rev-parse", "HEAD:art") != gittest.Git(t, child, "rev-parse", "HEAD") {
		t.Fatal("parent pointer does not name the delivered child commit")
	}
}

// siblingCheckFixture fails a check that sees flag.txt in the dependency
// folder next to it, and records the dependency's files it saw.
type siblingCheckFixture struct {
	noWorkerCommands
	seen *[]string
}

func (f siblingCheckFixture) Run(_ context.Context, request checks.Request) (checks.Result, error) {
	entries, err := os.ReadDir(filepath.Join(request.Worktree, "..", "dependency"))
	if err != nil {
		return checks.Result{}, err
	}
	code := 0
	for _, entry := range entries {
		*f.seen = append(*f.seen, entry.Name())
		if entry.Name() == "flag.txt" {
			code = 1
		}
	}
	return checks.Result{TreeID: request.TreeID, Command: request.Command, Passed: code == 0, ExitCode: &code}, nil
}

// The operator commits in a folder the milestone didn't change: the combined
// work is checked again with that folder as they have it now, and the
// check that reads it decides whether the milestone is delivered.
func TestRecheckSeesTheOperatorsMovedUnchangedFolder(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"notes.txt", "flag.txt"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			e, s, second := twoFolderDelivery(t)
			sibling, err := e.cfg.Workspaces.Create(ctx, filepath.Join(filepath.Dir(s.Repository.Folder), "dependency"))
			if err != nil {
				t.Fatal(err)
			}
			s.Members = append(s.Members, memberState{ID: "dependency", Name: "dependency", Repository: sibling, Anchor: sibling.InitialTip})
			s.Plan.Parts[1].Dependencies = []string{"p-main"}
			s.Completed = map[string]partReceipt{"p-main": {ID: "p-main"}}
			partFolders(t, e, s)
			var seen []string
			e.cfg.Checks = siblingCheckFixture{seen: &seen}
			operatorCommit(t, sibling.Folder, file)
			moved := operatorHead(t, sibling)
			err = e.deliver(ctx, s)
			if !slices.Contains(seen, file) {
				t.Fatalf("the recheck did not see the operator's %s: saw %v", file, seen)
			}
			if s.Members[2].Anchor != moved {
				t.Fatalf("the unchanged folder's base %s is not the operator's branch %s", s.Members[2].Anchor, moved)
			}
			if file == "notes.txt" {
				if err != nil || !s.Done {
					t.Fatalf("the passing recheck did not deliver: done=%v err=%v", s.Done, err)
				}
				expectDelivered(t, s.Repository.Folder, "result.txt")
				expectDelivered(t, second.Folder, "part.txt")
				return
			}
			var failure *workFailure
			if !errors.As(err, &failure) || s.Delivery != nil {
				t.Fatalf("a failing recheck should go to the Lead with the delivery dropped: %v", err)
			}
			if _, ok := s.Completed["p-tests"]; ok {
				t.Fatal("the part whose check failed still counts as done")
			}
			if _, err := os.Stat(filepath.Join(s.Repository.Folder, "result.txt")); !os.IsNotExist(err) {
				t.Fatalf("a folder changed although the recheck failed: %v", err)
			}
		})
	}
}

// A refusal that isn't about the operator's files, once one folder has the
// milestone, holds the delivery and pauses with Git's message instead of
// dropping it. Once the operator has fixed it, the next pass finishes
// the other folder.
func TestRefusalAfterOneFolderIsDeliveredHoldsTheDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, second := twoFolderDelivery(t)
	first := s.Delivery.Members[0].Candidate
	if err := e.cfg.Workspaces.Deliver(ctx, s.Repository, first); err != nil {
		t.Fatal(err)
	}
	refused := &workspace.DeliveryRefusedError{Detail: "git lfs: an object is missing"}
	err := e.settleRefusedDelivery(ctx, s, refused)
	var failure *workFailure
	if !errors.Is(err, refused) || errors.As(err, &failure) || s.Delivery == nil {
		t.Fatalf("the refusal dropped the started delivery: %v", err)
	}
	if err := e.execute(ctx, s); err != nil || !s.Done || e.parked(ctx, s) {
		t.Fatalf("the next pass did not finish the delivery: done=%v err=%v", s.Done, err)
	}
	if head := operatorHead(t, s.Repository); head != first.Candidate {
		t.Fatalf("the delivered folder was replayed: %s", head)
	}
	expectDelivered(t, second.Folder, "part.txt")
}
