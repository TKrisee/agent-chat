//go:build unix

package githubpr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ghFolder holds the stand-in gh. It is written once, because macOS checks
// every new program at its first start.
var ghFolder string

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	var err error
	if ghFolder, err = os.MkdirTemp("", "slop-machine-fake-gh-"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(ghFolder)
	if err := os.WriteFile(filepath.Join(ghFolder, "gh"), []byte(ghScript), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// ghScript records its calls and answers from files in $FAKE_GH: view,
// feedback, checks and comments. Like gh, it refuses a second pull request
// for a branch, and any write while there is a file called refuse.
const ghScript = `#!/bin/sh
cd "$FAKE_GH" || exit 1
printf '%s\n' "$*" >> calls
printf '%s' "$GH_TOKEN $GH_HOST" > env
case "$*" in
"pr create"*) cat > body; if [ -f created ]; then echo "a pull request for branch already exists" >&2; exit 1; fi; touch created ;;
"pr view"*reviews*) cat feedback ;;
"pr view"*) cat view ;;
*statusCheckRollup*) cat checks ;;
"pr merge"*|"pr edit"*|*enablePullRequestAutoMerge*) if [ -f refuse ]; then echo "Pull request is not mergeable" >&2; exit 1; fi ;;
"api repos/fixture/project/pulls/9/comments?per_page=100") cat comments ;;
*) exit 1 ;;
esac
`

// fakeGH puts the stand-in gh on PATH, with a folder of its own for this
// test's answers and calls.
func fakeGH(t *testing.T) (*Client, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", ghFolder+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_GH", dir)
	t.Setenv("GH_TOKEN", "the operator's own token")
	return New(func(context.Context) (string, error) { return "synthetic", nil }), dir
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func calls(t *testing.T, dir string) []string {
	data, _ := os.ReadFile(filepath.Join(dir, "calls"))
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

var (
	sha  = strings.Repeat("a", 40)
	repo = Repository{Owner: "fixture", Name: "project"}
	view = `{"number":9,"id":"PR_node9","url":"https://github.com/fixture/project/pull/9","state":"OPEN","baseRefName":"main","headRefName":"milestone/one","headRefOid":"` + sha + `"}`
	open = PullRequest{Number: 9, ID: "PR_node9", URL: "https://github.com/fixture/project/pull/9", State: "OPEN", Base: "main", Head: "milestone/one", HeadSHA: sha}
)

func TestEnsureOpensThePullRequestOnceWithTheAppsToken(t *testing.T) {
	client, dir := fakeGH(t)
	write(t, dir, "view", view)
	request := Request{Repository: repo, Base: "main", Head: "milestone/one", Title: "Fixture", Body: "Synthetic milestone."}
	for range 2 {
		if pr, err := client.Ensure(t.Context(), request); err != nil || pr != open || !pr.Open() || pr.Merged() {
			t.Fatalf("ensure: %+v %v", pr, err)
		}
	}
	got := calls(t, dir)
	if strings.Contains(strings.Join(got, "\n"), "synthetic") {
		t.Fatal("the token is in gh's arguments")
	}
	if got[0] != "pr create --repo=fixture/project --head=milestone/one --base=main --title=Fixture --body-file=-" ||
		!strings.HasPrefix(got[1], "pr view milestone/one --repo=fixture/project ") {
		t.Fatalf("calls: %q", got)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, "body")); string(body) != "Synthetic milestone." {
		t.Fatalf("body: %q", body)
	}
	if env, _ := os.ReadFile(filepath.Join(dir, "env")); string(env) != "synthetic github.com" {
		t.Fatalf("gh ran with %q instead of the app's token", env)
	}
	// All GitHub has is the merged pull request of an earlier branch of that name.
	write(t, dir, "view", strings.Replace(view, "OPEN", "MERGED", 1))
	if pr, err := client.Ensure(t.Context(), request); !errors.Is(err, ErrRefused) {
		t.Fatalf("an old pull request was taken for a new one: %+v %v", pr, err)
	}
}

func TestMergeOnlyAtTheCheckedCommit(t *testing.T) {
	client, dir := fakeGH(t)
	now, wait := client.Merge(t.Context(), repo, open, sha, false), client.Merge(t.Context(), repo, open, sha, true)
	got := calls(t, dir)
	if now != nil || wait != nil || got[0] != "pr merge 9 --repo=fixture/project --auto --merge --match-head-commit="+sha {
		t.Fatalf("merge: %v %v %q", now, wait, got)
	}
	// gh pr merge --auto merges at once when no check is required, so while
	// checks run only GitHub's own auto-merge is asked for.
	if !strings.Contains(got[1], "enablePullRequestAutoMerge(input:{pullRequestId:$id,expectedHeadOid:$oid,mergeMethod:MERGE})") ||
		!strings.HasPrefix(got[1], "api graphql") || !strings.HasSuffix(got[1], "-f id=PR_node9 -f oid="+sha) {
		t.Fatalf("auto-merge: %s", got[1])
	}
	write(t, dir, "refuse", "")
	for _, wait := range []bool{false, true} {
		if err := client.Merge(t.Context(), repo, open, sha, wait); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not mergeable") {
			t.Fatalf("refused merge: %v", err)
		}
	}
}

func TestRetargetChangesTheBaseOnly(t *testing.T) {
	client, dir := fakeGH(t)
	if err := client.Retarget(t.Context(), repo, 9, "main"); err != nil {
		t.Fatal(err)
	}
	if got := calls(t, dir); got[0] != "pr edit 9 --repo=fixture/project --base=main" {
		t.Fatalf("retarget calls: %q", got)
	}
}

func TestChecksReadGitHubsSummary(t *testing.T) {
	client, dir := fakeGH(t)
	if got := client.Checks(t.Context(), repo, sha); got != ChecksPending {
		t.Fatalf("unreadable: %s", got)
	}
	for state, want := range map[string]Checks{"NONE": ChecksNone, "SUCCESS": ChecksPassed, "FAILURE": ChecksFailed, "ERROR": ChecksFailed,
		"PENDING": ChecksPending, "EXPECTED": ChecksPending, "": ChecksPending} {
		write(t, dir, "checks", state+"\n")
		if got := client.Checks(t.Context(), repo, sha); got != want {
			t.Fatalf("%q: %s", state, got)
		}
	}
}

func TestFeedbackPassesGitHubsReviewsCommentsAndChecksAsText(t *testing.T) {
	client, dir := fakeGH(t)
	write(t, dir, "feedback", `{"statusCheckRollup":[
{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"FAILURE","workflowName":"CI"},
{"__typename":"CheckRun","name":"lint","status":"IN_PROGRESS","conclusion":""},
{"__typename":"StatusContext","context":"coverage","state":"SUCCESS"}],
"reviews":[{"author":{"login":"alice"},"state":"CHANGES_REQUESTED","body":"Please handle the empty wave."}],
"comments":[{"author":{"login":"ci-helper"},"body":"Coverage dropped by 2 %."}]}`)
	write(t, dir, "comments", `[{"user":{"login":"alice"},"body":"Off by one.","path":"Assets/Scripts/Wave.cs","line":42},{"user":{"login":"bob"},"body":"Outdated.","path":"old.cs","line":null}]`)
	summary, err := client.Feedback(t.Context(), repo, open)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Pull request #9 (milestone/one into main)",
		"- check build: FAILURE",
		"- check lint: IN_PROGRESS",
		"- check coverage: SUCCESS",
		"- review by alice (CHANGES_REQUESTED): Please handle the empty wave.",
		"- code comment by alice on Assets/Scripts/Wave.cs line 42: Off by one.",
		"- comment by ci-helper: Coverage dropped by 2 %.",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary lacks %q:\n%s", want, summary)
		}
	}
}

func TestMissingGHIsUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	client := New(func(context.Context) (string, error) { return "synthetic", nil })
	if _, err := client.Read(t.Context(), repo, 9); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing gh: %v", err)
	}
}
