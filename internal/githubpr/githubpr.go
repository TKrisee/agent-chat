// Package githubpr opens, reads and merges the app's pull requests with the
// gh CLI. gh runs with GH_TOKEN set to the app's GitHub App token, which no
// agent ever sees.
package githubpr

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/debug"
)

var (
	// ErrUnavailable: there is no gh or no GitHub sign-in.
	ErrUnavailable = errors.New("GitHub pull requests are unavailable")
	// ErrRefused: gh ran and failed.
	ErrRefused = errors.New("GitHub could not perform the pull request operation")
)

type Repository struct{ Owner, Name string }

type Request struct {
	Repository              Repository
	Base, Head, Title, Body string
}

type PullRequest struct {
	Number int
	// ID is GitHub's node ID, which auto-merge needs.
	ID, URL string
	// State is GitHub's: OPEN, CLOSED or MERGED.
	State   string
	Base    string `json:"baseRefName"`
	Head    string `json:"headRefName"`
	HeadSHA string `json:"headRefOid"`
}

func (p PullRequest) Open() bool   { return p.State == "OPEN" }
func (p PullRequest) Merged() bool { return p.State == "MERGED" }

type Service interface {
	// Ensure opens a pull request, or finds the one the head branch has.
	Ensure(context.Context, Request) (PullRequest, error)
	Read(context.Context, Repository, int) (PullRequest, error)
	// Checks is GitHub's own summary of the checks on one commit.
	Checks(ctx context.Context, repo Repository, commit string) Checks
	// Merge merges the pull request at exactly head. With wait, only GitHub's
	// auto-merge may merge it, once the required checks have passed. Without,
	// gh merges now when GitHub can, and otherwise turns auto-merge on. Read
	// tells which happened.
	Merge(ctx context.Context, repo Repository, pr PullRequest, head string, wait bool) error
	Retarget(ctx context.Context, repo Repository, number int, base string) error
	// Feedback is what reviewers and checks said about the pull request.
	Feedback(context.Context, Repository, PullRequest) (string, error)
}

type Checks string

const (
	// ChecksNone: GitHub shows no checks. Its branch rules still decide
	// whether a merge is allowed.
	ChecksNone   Checks = "none"
	ChecksPassed Checks = "passed"
	ChecksFailed Checks = "failed"
	// ChecksPending is also the answer while they can't be read.
	ChecksPending Checks = "pending"
)

type Client struct {
	gh    string
	token func(context.Context) (string, error)
}

// New finds gh on PATH. Without it every call returns ErrUnavailable.
func New(token func(context.Context) (string, error)) *Client {
	gh, _ := exec.LookPath("gh")
	return &Client{gh: gh, token: token}
}

// run runs gh with the app's token.
func (c *Client) run(ctx context.Context, stdin string, args ...string) (out []byte, err error) {
	defer debug.Took("gh", "args", args)(&err)
	if c.gh == "" || c.token == nil {
		return nil, ErrUnavailable
	}
	token, err := c.token(ctx)
	if err != nil || token == "" {
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.gh, args...)
	// Later entries win, so the app's token and github.com replace any of the
	// operator's own.
	cmd.Env = append(os.Environ(), "GH_TOKEN="+token, "GH_HOST=github.com", "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1")
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err = cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrRefused, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (r Repository) flag() string { return "--repo=" + r.Owner + "/" + r.Name }

// view reads fields of the pull request with that number or head branch.
func (c *Client) view(ctx context.Context, repo Repository, pr, fields string, out any) error {
	raw, err := c.run(ctx, "", "pr", "view", pr, repo.flag(), "--json="+fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (c *Client) read(ctx context.Context, repo Repository, pr string) (PullRequest, error) {
	var out PullRequest
	err := c.view(ctx, repo, pr, "number,id,url,state,baseRefName,headRefName,headRefOid", &out)
	return out, err
}

func (c *Client) Read(ctx context.Context, repo Repository, number int) (PullRequest, error) {
	return c.read(ctx, repo, strconv.Itoa(number))
}

func (c *Client) Ensure(ctx context.Context, request Request) (PullRequest, error) {
	// gh refuses a second pull request for a branch, so after a crash the
	// first one is found. A closed one is of an earlier branch of that name.
	_, refused := c.run(ctx, request.Body, "pr", "create", request.Repository.flag(), "--head="+request.Head, "--base="+request.Base,
		"--title="+request.Title, "--body-file=-")
	pr, err := c.read(ctx, request.Repository, request.Head)
	if err != nil || refused != nil && !pr.Open() {
		return PullRequest{}, cmp.Or(refused, err)
	}
	return pr, nil
}

const enableAutoMerge = `mutation($id:ID!,$oid:GitObjectID!){enablePullRequestAutoMerge(input:{pullRequestId:$id,expectedHeadOid:$oid,mergeMethod:MERGE}){clientMutationId}}`

func (c *Client) Merge(ctx context.Context, repo Repository, pr PullRequest, head string, wait bool) error {
	args := []string{"pr", "merge", strconv.Itoa(pr.Number), repo.flag(), "--auto", "--merge", "--match-head-commit=" + head}
	if wait {
		// gh pr merge --auto merges at once when no check is required.
		args = []string{"api", "graphql", "-f", "query=" + enableAutoMerge, "-f", "id=" + pr.ID, "-f", "oid=" + head}
	}
	_, err := c.run(ctx, "", args...)
	return err
}

func (c *Client) Retarget(ctx context.Context, repo Repository, number int, base string) error {
	_, err := c.run(ctx, "", "pr", "edit", strconv.Itoa(number), repo.flag(), "--base="+base)
	return err
}

const checksState = `query($owner:String!,$name:String!,$oid:GitObjectID!){repository(owner:$owner,name:$name){object(oid:$oid){...on Commit{statusCheckRollup{state}}}}}`

func (c *Client) Checks(ctx context.Context, repo Repository, commit string) Checks {
	out, _ := c.run(ctx, "", "api", "graphql", "-f", "query="+checksState, "-f", "owner="+repo.Owner, "-f", "name="+repo.Name, "-f", "oid="+commit,
		"--jq", `.data.repository.object | select(.) | .statusCheckRollup.state // "NONE"`)
	switch strings.TrimSpace(string(out)) {
	case "NONE":
		return ChecksNone
	case "SUCCESS":
		return ChecksPassed
	case "FAILURE", "ERROR":
		return ChecksFailed
	}
	return ChecksPending
}

// Feedback returns GitHub's own reviews, comments and checks as plain text.
// Agents can't run gh, so this is how the Lead reads them.
func (c *Client) Feedback(ctx context.Context, repo Repository, pr PullRequest) (string, error) {
	type author struct{ Login string }
	var view struct {
		// A check run, or a commit status with a context and a state instead.
		StatusCheckRollup []struct{ Name, Status, Conclusion, Context, State string }
		Reviews           []struct {
			Author      author
			State, Body string
		}
		Comments []struct {
			Author author
			Body   string
		}
	}
	number := strconv.Itoa(pr.Number)
	if err := c.view(ctx, repo, number, "statusCheckRollup,reviews,comments", &view); err != nil {
		return "", err
	}
	// gh pr view has no comments on code.
	raw, err := c.run(ctx, "", "api", "repos/"+repo.Owner+"/"+repo.Name+"/pulls/"+number+"/comments?per_page=100")
	if err != nil {
		return "", err
	}
	var code []struct {
		User       author
		Path, Body string
		Line       int
	}
	if err := json.Unmarshal(raw, &code); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Pull request #%d (%s into %s), head %s.\n", pr.Number, pr.Head, pr.Base, pr.HeadSHA)
	for _, check := range view.StatusCheckRollup {
		fmt.Fprintf(&b, "- check %s: %s\n", cmp.Or(check.Name, check.Context), cmp.Or(check.Conclusion, check.State, check.Status))
	}
	for _, review := range view.Reviews {
		fmt.Fprintf(&b, "- review by %s (%s): %s\n", review.Author.Login, review.State, review.Body)
	}
	for _, comment := range code {
		fmt.Fprintf(&b, "- code comment by %s on %s line %d: %s\n", comment.User.Login, comment.Path, comment.Line, comment.Body)
	}
	for _, comment := range view.Comments {
		fmt.Fprintf(&b, "- comment by %s: %s\n", comment.Author.Login, comment.Body)
	}
	return b.String(), nil
}
