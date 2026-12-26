package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

// fakeGitHub merges pull requests in the bare repositories under root, as
// GitHub does: with a merge commit, and only at the commit it is asked for.
type fakeGitHub struct {
	t      *testing.T
	root   string
	mu     sync.Mutex
	refuse error           // what it answers to a new pull request
	barred error           // what it answers to a merge
	unread error           // what it answers to a look at the checks
	checks githubpr.Checks // "" is none
	looked int             // how often the checks were read
	onOpen func()
	open   map[string]githubpr.PullRequest
	opened []githubpr.Request
	merged []string // as in "app#1"
}

func (g *fakeGitHub) Ensure(_ context.Context, r githubpr.Request) (githubpr.PullRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refuse != nil {
		return githubpr.PullRequest{}, g.refuse
	}
	key := r.Repository.Name + ":" + r.Head
	if _, ok := g.open[key]; !ok {
		if g.onOpen != nil {
			g.onOpen()
		}
		g.opened = append(g.opened, r)
		n := len(g.opened)
		g.open[key] = githubpr.PullRequest{Number: n, State: "OPEN", URL: fmt.Sprintf("https://github.com/%s/%s/pull/%d", r.Repository.Owner, r.Repository.Name, n)}
	}
	return g.open[key], nil
}

func (g *fakeGitHub) Checks(context.Context, githubpr.Repository, string) (githubpr.Checks, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.looked++
	return g.checks, g.unread
}

func (g *fakeGitHub) Merge(_ context.Context, repo githubpr.Repository, pr githubpr.PullRequest, head string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.barred != nil {
		return g.barred
	}
	bare := filepath.Join(g.root, repo.Owner, repo.Name+".git")
	for key, open := range g.open {
		if open == pr {
			branch := strings.TrimPrefix(key, repo.Name+":")
			if gittest.Git(g.t, bare, "rev-parse", branch) != head {
				return githubpr.ErrRefused
			}
			merged, err := exec.Command("git", "-C", bare, "merge-tree", "--write-tree", "main", head).Output()
			if err != nil {
				return fmt.Errorf("%w: it has conflicts", githubpr.ErrRefused)
			}
			files := strings.TrimSpace(string(merged))
			gittest.Git(g.t, bare, "update-ref", "refs/heads/main", gittest.Git(g.t, bare, "commit-tree", files, "-p", "main", "-p", head, "-m", "Merge pull request"))
			g.merged = append(g.merged, fmt.Sprintf("%s#%d", repo.Name, pr.Number))
			delete(g.open, key)
			return nil
		}
	}
	return githubpr.ErrRefused
}

func (g *fakeGitHub) Feedback(context.Context, githubpr.Repository, githubpr.PullRequest) (string, error) {
	return "- check build: FAILURE", nil
}

// goOnline allows pushing and gives the engine a GitHub with the bare
// repositories under root.
func goOnline(t *testing.T, e *Engine, root string) *fakeGitHub {
	t.Helper()
	allow := true
	if _, err := e.cfg.Store.UpdateSettingsWithCatalog(t.Context(), store.SettingsPatch{AllowPush: &allow}, nil); err != nil {
		t.Fatal(err)
	}
	github := &fakeGitHub{t: t, root: root, open: map[string]githubpr.PullRequest{}}
	e.cfg.PullRequests, e.settling = github, 0
	return github
}

func followOnline(t *testing.T, folder, url string) {
	t.Helper()
	gittest.Git(t, folder, "remote", "add", "origin", url)
	gittest.Git(t, folder, "config", "branch.main.remote", "origin")
	gittest.Git(t, folder, "config", "branch.main.merge", "refs/heads/main")
}

// onlineProject is a project whose finished parts go online: its worker
// writes a file named after the part, m1.txt when it is the only one.
type onlineProject struct {
	anyRemoteProject
	github *fakeGitHub
	online string // the bare repository of its remote
	// during runs while a part's worker is at work, before it writes.
	during func(part string)
	mu     sync.Mutex
	lead   []string // the Lead's prompts
}

func newOnlineProject(t *testing.T, url string, parts ...string) *onlineProject {
	t.Helper()
	var root string
	path := url[strings.Index(url, "/")+2:]
	path = path[strings.Index(path, "/")+1:]
	p := &onlineProject{anyRemoteProject: newAnyRemoteProject(t, true, func(at string) string {
		root = at
		sshRemote(t, root, filepath.Join(root, "project"), path)
		return url
	})}
	p.online, p.github = filepath.Join(root, path), goOnline(t, p.engine, root)
	if len(parts) == 0 {
		return p
	}
	only := p.state.Plan.Parts[0]
	p.state.Plan.Parts = nil
	for i, id := range parts {
		part := only
		part.ID, part.Title, part.Check.Command = id, "Write "+id, "test -f "+id+".txt"
		if i > 0 {
			part.Dependencies = []string{parts[i-1]}
		}
		p.state.Plan.Parts = append(p.state.Plan.Parts, part)
	}
	named := regexp.MustCompile(`Your part is (p-\S+) `)
	p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
			write := func(name, body string) (*runner.Turn, error) {
				if err := os.WriteFile(filepath.Join(opts.CWD, name), []byte(body), 0o600); err != nil {
					return nil, err
				}
				return jsonTurn(workerReport{Status: "done", Summary: "Wrote " + name + ".\nMore about it."})
			}
			if opts.Role == "lead" {
				p.mu.Lock()
				p.lead = append(p.lead, turn.Input)
				p.mu.Unlock()
				if !strings.Contains(turn.Input, "Review milestone ") {
					return jsonTurn(leadTurn{}) // it reads the app's messages, and says nothing
				}
				return jsonTurn(leadTurn{Done: true, Review: &review{Milestone: 1, Revision: p.state.Plan.Revision, Verdict: "accept", Summary: "Ready."}})
			}
			if rest, ok := strings.CutPrefix(turn.Input, "Resolve the merge conflicts in "); ok {
				name, _, _ := strings.Cut(rest, ". ")
				return write(name, "both\n")
			}
			id := named.FindStringSubmatch(turn.Input)[1]
			if p.during != nil {
				p.during(id)
			}
			answer, err := write(id+".txt", id+"\n")
			return answer, errors.Join(err, callRunCheck(ctx))
		}), nil
	})}}
	return p
}

// run builds the milestone, with the Lead reading what the app tells it.
func (p *onlineProject) run(t *testing.T) {
	t.Helper()
	err := p.engine.executeMilestone(t.Context(), p.state)
	for ; errors.Is(err, errInputPending); err = p.engine.executeMilestone(t.Context(), p.state) {
		if err := answerChat(t, p.engine, p.state); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil || !p.state.Done {
		t.Fatalf("the milestone did not finish: %v", err)
	}
}

// waitOnline waits until main has a file online.
func (p *onlineProject) waitOnline(t *testing.T, name string) {
	for end := time.Now().Add(20 * time.Second); !slices.Contains(strings.Fields(gittest.Git(t, p.online, "ls-tree", "--name-only", "main")), name); {
		if time.Now().After(end) {
			t.Errorf("%s isn't in main online", name)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// addOnline commits a file to main online, as somebody else would.
func (p *onlineProject) addOnline(t *testing.T, name, body string) {
	clone := t.TempDir()
	gittest.Git(t, clone, "clone", "--quiet", "--template=", p.online, ".")
	gittest.Commit(t, clone, gittest.Files{name: body})
	gittest.Git(t, clone, "push", "--quiet", "origin", "HEAD:main")
}

// said returns the app's messages with this text.
func (p *onlineProject) said(t *testing.T, text string) []store.Message {
	t.Helper()
	messages, err := p.db.FilterMessages(t.Context(), p.state.ChannelID, "", false, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(messages, func(m store.Message) bool { return !strings.Contains(m.Text, text) })
}

const onGitHub = "ssh://git@github.com/example/app.git"

// A finished part is in main online while the next one is still at work, with
// a pull request of its own. The customer's folder gets both with the
// milestone, as the very commits that are online, and the Lead knows.
func TestEachFinishedPartIsMergedAtOnce(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one", "p-two")
	p.during = func(part string) {
		if part == "p-two" {
			p.waitOnline(t, "p-one.txt")
			if _, err := os.Stat(filepath.Join(p.folder, "p-one.txt")); err == nil {
				t.Error("the customer's folder changed during the milestone")
			}
		}
	}
	p.run(t)
	if got := strings.Join(p.github.merged, " "); got != "app#1 app#2" {
		t.Fatalf("merged %q", got)
	}
	if first := p.github.opened[0]; first.Title != "Write p-one" || first.Body != "- **Write p-one**: Wrote p-one.txt.\n" || first.Base != "main" {
		t.Fatalf("the pull request: %+v", first)
	}
	p.waitOnline(t, "p-two.txt")
	expectDelivered(t, p.folder, "p-one.txt", "p-two.txt")
	if gittest.Git(t, p.online, "merge-base", "main", gittest.Git(t, p.folder, "rev-parse", "HEAD")) != gittest.Git(t, p.folder, "rev-parse", "HEAD") {
		t.Fatal("the folder has commits that aren't online")
	}
	for _, part := range []string{"p-one", "p-two"} {
		if said := p.said(t, "“Write "+part+"” is merged into main online, [#"); len(said) != 1 {
			t.Fatalf("the merge of %s was said %d times:\n%s", part, len(said), p.chat(t))
		}
	}
	review := p.lead[len(p.lead)-1]
	if !strings.Contains(review, "All finished parts are merged.") || !strings.Contains(review, "The customer's own project folder doesn't have these yet.") || !strings.Contains(review, "- Write p-two") {
		t.Fatalf("the Lead isn't told where the work is:\n%s", review)
	}
	if text := p.engine.whereWorkIs(t.Context(), p.state); !strings.Contains(text, "The customer's own project folder has all finished parts.") {
		t.Fatalf("after the delivery the Lead reads: %s", text)
	}
}

// What others put online comes into the work, an agent brings a clash
// together, and the Lead hears of it.
func TestWhatOthersPutOnlineComesIn(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one", "p-two")
	p.during = func(part string) {
		if part == "p-one" {
			p.addOnline(t, "p-one.txt", "theirs\n")
			p.addOnline(t, "other.txt", "other\n")
		} else {
			p.waitOnline(t, "p-one.txt")
		}
	}
	p.run(t)
	expectDelivered(t, p.folder, "p-one.txt", "p-two.txt", "other.txt")
	if got := gittest.Git(t, p.online, "show", "main:p-one.txt"); got != "both" {
		t.Fatalf("the clash became %q", got)
	}
	if said := p.said(t, "Others changed main online."); len(said) == 0 || said[0].TargetMemberID != leadID(p.state.ProjectID) || said[0].Detail == "" {
		t.Fatalf("the Lead didn't hear of it: %+v", said)
	}
}

// When GitHub doesn't let the app merge, the reason is in the chat once, the
// milestone still reaches the customer's folder, and the app tries again by
// itself, also after the project's last milestone.
func TestWhatCannotBeMergedIsSaidOnceAndTriedAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		refuse  error
		barred  error
		unread  error
		checks  githubpr.Checks
		text    string
		detail  string
		forLead bool
	}{
		"no access":     {refuse: githubpr.ErrNotAllowed, text: "press Choose repos", detail: "a permission is missing"},
		"may not merge": {barred: githubpr.ErrNotAllowed, text: "doesn't let the app merge pull request [#1]", detail: "a permission is missing"},
		"may not read":  {unread: githubpr.ErrNotAllowed, text: "doesn't let the app read the checks of pull request [#1]", detail: "a permission is missing"},
		"no sign-in":    {refuse: githubpr.ErrSignedOut, text: "sign in to GitHub"},
		"failed checks": {checks: githubpr.ChecksFailed, text: "checks failed on pull request [#1]", detail: "- check build: FAILURE", forLead: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newOnlineProject(t, onGitHub, "p-one", "p-two")
			p.github.refuse, p.github.barred, p.github.unread, p.github.checks = tc.refuse, tc.barred, tc.unread, tc.checks
			p.run(t)
			expectDelivered(t, p.folder, "p-one.txt", "p-two.txt")
			said := p.said(t, tc.text)
			if len(said) != 1 || !strings.Contains(said[0].Detail, tc.detail) || (said[0].TargetMemberID == leadID(p.state.ProjectID)) != tc.forLead {
				t.Fatalf("said %+v", said)
			}
			if text, _ := p.engine.leadChat(t.Context(), p.state, nil); !strings.Contains(text, "Not merged yet:\n- Write p-one\n- Write p-two") {
				t.Fatalf("the Lead reads: %s", text)
			}
			p.github.mu.Lock()
			p.github.refuse, p.github.barred, p.github.unread, p.github.checks = nil, nil, nil, ""
			p.github.mu.Unlock()
			p.engine.publishAgain(p.state, 0)
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- p.engine.Run(ctx) }()
			p.waitOnline(t, "p-two.txt")
			for end := time.Now().Add(20 * time.Second); loadState(t, p.engine, p.state.ChannelID).BranchMode.Left; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the app goes on looking")
				}
			}
			stop()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if said := p.said(t, "2 finished tasks are merged into main online"); len(said) != 1 {
				t.Fatalf("the merge wasn't said:\n%s", p.chat(t))
			}
		})
	}
}

// While GitHub's checks run on a part, the next one waits: on the same branch
// it would start them again, and nothing would ever be merged.
func TestPartsWaitForTheChecksOfTheOneBefore(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one", "p-two")
	p.github.checks = githubpr.ChecksPending
	p.during = func(part string) {
		for p.github.mu.Lock(); part == "p-two" && p.github.looked == 0; p.github.mu.Lock() {
			p.github.mu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
		p.github.mu.Unlock()
	}
	p.run(t)
	expectDelivered(t, p.folder, "p-one.txt", "p-two.txt") // the milestone doesn't wait for GitHub
	branch := gittest.Git(t, p.online, "for-each-ref", "--format=%(refname:short)", "refs/heads/slop-machine")
	if files := gittest.Git(t, p.online, "ls-tree", "--name-only", branch); files != "README.md\np-one.txt" {
		t.Fatalf("the branch holds %q while its checks run", files)
	}
	p.github.checks = githubpr.ChecksPassed
	p.engine.publish(t.Context(), p.state, func(step func() error) error { return step() })
	if got := strings.Join(p.github.merged, " "); got != "app#1 app#2" || p.github.opened[1].Title != "Write p-two" {
		t.Fatalf("merged %q", got)
	}
}

// When others change the same while the checks run, what was uploaded doesn't
// go in any more. The work with both sides in it does.
func TestAClashDuringTheChecksIsResolvedOnTop(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one")
	p.github.checks = githubpr.ChecksPending
	p.run(t)
	p.addOnline(t, "p-one.txt", "theirs\n")
	p.github.checks = githubpr.ChecksPassed
	p.engine.publish(t.Context(), p.state, func(step func() error) error { return step() })
	if got := gittest.Git(t, p.online, "show", "main:p-one.txt"); got != "both" || p.state.BranchMode.Left {
		t.Fatalf("main holds %q online:\n%s", got, p.chat(t))
	}
}

// Nothing goes on top of work that waits only for a permission.
func TestWorkThatMayNotBeMergedStaysAsItIs(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one")
	p.github.checks, p.github.barred = githubpr.ChecksPassed, githubpr.ErrNotAllowed
	p.run(t)
	uploaded := gittest.Git(t, p.online, "for-each-ref", "refs/heads/slop-machine")
	integrateFiles(t, p.engine.cfg.Workspaces, p.state.Repository, gittest.Files{"newer.txt": "newer\n"})
	p.engine.publish(t.Context(), p.state, func(step func() error) error { return step() })
	if now := gittest.Git(t, p.online, "for-each-ref", "refs/heads/slop-machine"); uploaded == "" || now != uploaded {
		t.Fatalf("uploaded %q, then %q", uploaded, now)
	}
	p.github.barred = nil
	for range 2 {
		p.engine.publish(t.Context(), p.state, func(step func() error) error { return step() })
	}
	if got := gittest.Git(t, p.online, "show", "main:newer.txt"); got != "newer" {
		t.Fatalf("main holds %q\n%s", got, p.chat(t))
	}
}

// Turned off between the upload and the merge, uploading ends there.
func TestNothingIsMergedOncePushingIsOff(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one")
	off := false
	p.github.onOpen = func() {
		if _, err := p.db.UpdateSettingsWithCatalog(t.Context(), store.SettingsPatch{AllowPush: &off}, nil); err != nil {
			t.Error(err)
		}
	}
	p.run(t)
	if len(p.github.merged) != 0 || len(p.github.opened) != 1 {
		t.Fatalf("merged %q after pushing was turned off", p.github.merged)
	}
	expectDelivered(t, p.folder, "p-one.txt")
}

// A part the Lead drops after it went online stays in the work: only a new
// part can undo it.
func TestADroppedPartThatIsOnlineStays(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one", "p-two")
	p.during = func(part string) {
		if part != "p-two" {
			return
		}
		p.waitOnline(t, "p-one.txt")
		applied := make(chan struct{})
		p.engine.hand(p.state.ChannelID, func(_ context.Context, s *projectState) error {
			defer close(applied)
			next := s.Plan
			next.Revision, next.Parts = 2, slices.Clone(next.Parts[1:])
			next.Parts[0].Dependencies, next.Changes = nil, planChanges{Keep: []string{"p-two"}, Cancel: []string{"p-one"}}
			applyRevision(s, next)
			return nil
		})
		<-applied
	}
	p.run(t)
	expectDelivered(t, p.folder, "p-one.txt", "p-two.txt")
	p.waitOnline(t, "p-two.txt")
}

// The customer's own commits join the work in their folder, and never go
// online by themselves.
func TestTheCustomersOwnCommitsStayTheirs(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one")
	p.during = func(string) {
		gittest.Commit(t, p.folder, gittest.Files{"mine.txt": "mine\n", "p-one.txt": "mine\n"})
	}
	p.run(t)
	expectDelivered(t, p.folder, "mine.txt", "p-one.txt")
	if got := gittest.Git(t, p.folder, "show", "HEAD:p-one.txt"); got != "both" {
		t.Fatalf("the clash became %q", got)
	}
	if files := gittest.Git(t, p.online, "ls-tree", "--name-only", "main"); files != "README.md\np-one.txt" {
		t.Fatalf("online are %q", files)
	}
}

// The customer's own files go aside only for the update. One that clashes
// with the finished work stays in Git's stash, and the app says so.
func TestFilesInTheWayAreKept(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one", "p-two")
	p.during = func(part string) {
		if part != "p-two" {
			return
		}
		p.waitOnline(t, "p-one.txt")
		gittest.Write(t, p.folder, "p-one.txt", "mine\n")
		gittest.Write(t, p.folder, "README.md", "mine\nseed\n")
		got, err := p.engine.UpdateFolder(t.Context(), p.state.ProjectID, true, []string{"p-one.txt"})
		if err != nil || !strings.Contains(got.Note, "clash with them") {
			t.Errorf("the update: %+v %v", got, err)
		}
		if kept := gittest.Git(t, p.folder, "show", "stash@{0}^3:p-one.txt"); kept != "mine" {
			t.Errorf("the stash has %q", kept)
		}
		if own, err := os.ReadFile(filepath.Join(p.folder, "README.md")); err != nil || string(own) != "mine\nseed\n" {
			t.Errorf("a file that wasn't in the way became %q: %v", own, err)
		}
	}
	p.run(t)
	expectDelivered(t, p.folder, "p-one.txt", "p-two.txt")
}

// The button brings what is finished into the customer's folder during the
// milestone. Their unsaved files are named first, and put aside only when
// they say so.
func TestTheCustomerUpdatesTheirFolder(t *testing.T) {
	t.Parallel()
	p := newOnlineProject(t, onGitHub, "p-one", "p-two")
	gittest.Write(t, p.folder, "notes.txt", "never saved\n")
	p.engine.cfg.ProgramsWriting = func(_ context.Context, folders []string) []string {
		if !slices.Equal(folders, []string{p.folder}) {
			t.Errorf("looked in %q", folders)
		}
		return []string{"Editor"}
	}
	p.during = func(part string) {
		if part != "p-two" {
			return
		}
		p.waitOnline(t, "p-one.txt")
		for end := time.Now().Add(20 * time.Second); p.engine.FolderBehind(p.state.ProjectID) != 1 && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		gittest.Write(t, p.folder, "p-one.txt", "mine\n")
		update := func(anyway bool, seen ...string) store.FolderUpdate {
			got, err := p.engine.UpdateFolder(t.Context(), p.state.ProjectID, anyway, seen)
			if err != nil {
				t.Error(err)
			}
			return got
		}
		if got := update(false); !slices.Equal(got.Files, []string{"p-one.txt"}) || !slices.Equal(got.Programs, []string{"Editor"}) || p.engine.FolderBehind(p.state.ProjectID) != 1 {
			t.Errorf("files in the way: %+v", got)
		}
		if got := update(true, "other.txt"); !slices.Equal(got.Files, []string{"p-one.txt"}) || p.engine.FolderBehind(p.state.ProjectID) != 1 {
			t.Errorf("a file the customer hasn't seen named was put aside: %+v", got)
		}
		if err := os.Remove(filepath.Join(p.folder, "p-one.txt")); err != nil {
			t.Error(err)
		}
		gittest.Write(t, p.folder, "README.md", "mine\nseed\n")
		if got := update(false); len(got.Files) != 0 || len(got.Programs) != 1 || p.engine.FolderBehind(p.state.ProjectID) != 1 {
			t.Errorf("an open program: %+v", got)
		}
		if got := update(true); !strings.HasPrefix(got.Note, "Your project folder has the finished tasks now. The project was open in Editor.") || p.engine.FolderBehind(p.state.ProjectID) != 0 {
			t.Errorf("the update: %+v", got)
		}
		if got := update(false); got.Note != "Your folder already has everything that is finished." {
			t.Errorf("a second update: %+v", got)
		}
		if said := p.said(t, "Your project folder has the finished tasks now."); len(said) != 1 || said[0].Detail != "New there:\n- Write p-one" {
			t.Errorf("the chat says %+v", said)
		}
	}
	p.run(t)
	expectDelivered(t, p.folder, "p-one.txt", "p-two.txt")
	if said := p.said(t, "The project was open in Editor."); len(said) != 2 { // the update and the milestone
		t.Errorf("the chat says %+v", said)
	}
	if got, err := os.ReadFile(filepath.Join(p.folder, "README.md")); err != nil || string(got) != "mine\nseed\n" {
		t.Fatalf("the customer's own change became %q: %v", got, err)
	}
}
