package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

// namedPaths recognizes a directly scoped work target, not a path merely
// mentioned in the request. Absolute paths with spaces require a matching
// quote or backtick. No shell expansion or semantic path guessing is used.
func namedPaths(text string) []string {
	var paths []string
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "please ") {
			line = line[len("please "):]
			lower = strings.ToLower(line)
		}
		if excludedWork(lower) || referenceOnly(lower) {
			continue
		}
		if strings.HasPrefix(lower, "work across ") {
			across := strings.TrimSpace(line[len("work across "):])
			var found []string
			for len(found) < 4 {
				target := across
				start := 0
				if len(target) > 0 && (target[0] == 34 || target[0] == 39 || target[0] == 96) {
					start = 1
				}
				if strings.HasPrefix(target[start:], "~/") {
					if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
						target = target[:start] + home + target[start+1:]
					}
				}
				path, tail := pathToken(target)
				if path == "" {
					found = nil
					break
				}
				found = append(found, path)
				if tail == "" {
					break
				}
				if !strings.HasPrefix(strings.ToLower(tail), "and ") {
					found = nil
					break
				}
				across = tail[len("and "):]
				if len(found) == 4 {
					found = nil
				}
			}
			for _, path := range found {
				if !seen[path] {
					seen[path] = true
					paths = append(paths, path)
				}
			}
			continue
		}
		var path string
		switch {
		case strings.HasPrefix(lower, "repository:"):
			if candidate, tail := pathToken(line[len("repository:"):]); tail == "" {
				path = candidate
			}
		case strings.HasPrefix(lower, "target repository:"):
			if candidate, tail := pathToken(line[len("target repository:"):]); tail == "" {
				path = candidate
			}
		case strings.HasPrefix(lower, "work in "):
			candidate, tail := pathToken(line[len("work in "):])
			if tail == "" || (strings.HasPrefix(strings.ToLower(tail), "and ") && writeVerb(tail[len("and "):])) {
				path = candidate
			}
		case strings.HasPrefix(lower, "in "):
			candidate, tail := pathToken(line[len("in "):])
			if strings.HasPrefix(tail, ",") && writeVerb(strings.TrimSpace(tail[1:])) {
				path = candidate
			}
		default:
			// Also accept a simple imperative ending in "in /exact/repo".
			if i := strings.LastIndex(line, " in "); i >= 0 && writeVerb(line) {
				if candidate, tail := pathToken(line[i+len(" in "):]); tail == "" {
					path = candidate
				}
			}
		}
		if path != "" && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths
}

func pathToken(text string) (path, tail string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", ""
	}
	switch text[0] {
	case '"', '\'', 0x60:
		end := strings.IndexByte(text[1:], text[0])
		if end < 0 {
			return "", text
		}
		path, tail = text[1:end+1], text[end+2:]
		if strings.TrimSpace(tail) == "." {
			tail = ""
		}
	default:
		i := strings.IndexFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r == ',' })
		if i < 0 {
			path = text
		} else {
			path, tail = text[:i], text[i:]
		}
		// An unquoted path followed by sentence punctuation ("Work in /x/y.")
		// means the path without it; quote a path that really ends in one.
		if trimmed := strings.TrimRight(path, trailingPunctuation); len(trimmed) > 1 {
			path = trimmed
		}
	}
	if !filepath.IsAbs(path) || !utf8.ValidString(path) || strings.ContainsAny(path, "\x00\r\n") {
		return "", strings.TrimSpace(tail)
	}
	return path, strings.TrimSpace(tail)
}

func writeVerb(text string) bool {
	fields := strings.Fields(strings.ToLower(text))
	if len(fields) > 0 && fields[0] == "please" {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "add", "build", "change", "create", "edit", "extend", "fix", "implement", "improve", "modify", "refactor", "remove", "replace", "update":
		return true
	}
	return false
}

func referenceOnly(text string) bool {
	lower := strings.ToLower(text)
	for _, phrase := range []string{"reference only", "for reference", "as a reference", "example only", "read-only reference"} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func excludedWork(text string) bool {
	return strings.Contains(text, "do not ") || strings.Contains(text, "don't ") ||
		strings.Contains(text, "read only") || strings.Contains(text, "read-only") || strings.Contains(text, "leave unchanged")
}

func expectsExistingTarget(text string) bool {
	if referenceOnly(text) {
		return false
	}
	lower := strings.ToLower(text)
	for _, phrase := range []string{"this repository", "this repo", "current repository", "current repo", "the existing repository", "the existing repo"} {
		if strings.Contains(lower, phrase) && !excludedWork(lower) {
			return true
		}
	}
	return false
}

type namedRepository struct {
	path string
	repo workspace.Project
	// mentioned marks a repository the operator wrote verbatim but not in a
	// recognized work-scope phrase. Intake may select it; it is never forced.
	mentioned bool
}

// trailingPunctuation is sentence punctuation that commonly follows a path,
// as in "the project at /x/y: do z" or "(see /x/y)".
const trailingPunctuation = ":;,.)!?"

// mentionedPaths returns absolute paths written verbatim in the request on a
// path boundary: preceded by the start, whitespace, a quote or "(", and ended
// by whitespace, a quote or the end. Lines that exclude work or mark a path as
// reference-only contribute nothing. A standalone restriction on an adjacent
// line also rules out a mention. Each path is offered with and without
// trailing sentence punctuation; the caller keeps the one that exists.
func mentionedPaths(text string) [][]string {
	var found [][]string
	seen := map[string]bool{}
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		lower := strings.ToLower(line)
		if excludedWork(lower) || referenceOnly(lower) ||
			(index > 0 && standalonePathRestriction(lines[index-1])) ||
			(index+1 < len(lines) && standalonePathRestriction(lines[index+1])) {
			continue
		}
		for i := 0; i < len(line); i++ {
			if line[i] != '/' || (i > 0 && !strings.ContainsRune(" \t\"'`(", rune(line[i-1]))) {
				continue
			}
			end := i
			if i > 0 && strings.ContainsRune("\"'`", rune(line[i-1])) {
				quote := line[i-1]
				if j := strings.IndexByte(line[i:], quote); j > 0 {
					end = i + j
				}
			}
			if end == i {
				end = len(line)
				if j := strings.IndexFunc(line[i:], func(r rune) bool { return unicode.IsSpace(r) || r == '"' || r == '\'' || r == '`' }); j >= 0 {
					end = i + j
				}
			}
			raw := line[i:end]
			i = end
			trimmed := strings.TrimRight(raw, trailingPunctuation)
			var options []string
			for _, candidate := range []string{raw, trimmed} {
				if len(candidate) > 1 && filepath.IsAbs(candidate) && utf8.ValidString(candidate) && !strings.ContainsAny(candidate, "\x00\r") && !slices.Contains(options, candidate) {
					options = append(options, candidate)
				}
			}
			if len(options) > 0 && !seen[options[len(options)-1]] {
				seen[options[len(options)-1]] = true
				found = append(found, options)
			}
		}
	}
	return found
}

// A restriction without its own path can qualify the adjacent mention.
func standalonePathRestriction(line string) bool {
	return !strings.ContainsRune(line, '/') && (excludedWork(strings.ToLower(line)) || referenceOnly(line))
}

func (e *Engine) inspectNamed(ctx context.Context, text string) ([]namedRepository, error) {
	var repos []namedRepository
	paths := namedPaths(text)
	if len(paths) > 4 {
		return nil, errors.New("name at most four repositories to work across")
	}
	for _, path := range paths {
		repo, err := e.cfg.Workspaces.InspectExisting(ctx, path)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, fmt.Errorf("named target %q is not an accessible exact Git repository root: %w", path, err)
		}
		repos = append(repos, namedRepository{path: path, repo: repo})
	}
	if len(repos) > 0 {
		return repos, nil
	}
	// No recognized scope phrase: offer a single verbatim-mentioned Git
	// repository root to intake. Anything else (several mentions, files,
	// non-repositories) is left to the model and the existing clarifications.
	var mentioned []namedRepository
	for _, options := range mentionedPaths(text) {
		for _, path := range options {
			repo, err := e.cfg.Workspaces.InspectExisting(ctx, path)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil && repo.Folder == path {
				mentioned = append(mentioned, namedRepository{path: path, repo: repo, mentioned: true})
				break
			}
		}
	}
	if len(mentioned) == 1 {
		return mentioned, nil
	}
	return nil, nil
}

func namedTarget(repos []namedRepository, path string) (workspace.Project, error) {
	for _, named := range repos {
		if named.path == path {
			return named.repo, nil
		}
	}
	return workspace.Project{}, errors.New("please state which exact absolute Git repository path to change, for example Work in /path/to/repository; quote paths with spaces")
}

func matchesAttachment(planned *workspace.Project, named workspace.Project, messageID string) bool {
	return planned != nil && !planned.AppCreated && planned.AttachmentID == safeID(messageID) &&
		planned.Folder == named.Folder && planned.CommonDir == named.CommonDir &&
		planned.FolderIdentity == named.FolderIdentity && planned.CommonIdentity == named.CommonIdentity
}

func validateIntakeTarget(in intake, known map[string]*projectState, repos []namedRepository, operatorText string) error {
	if in.Route == "existing" {
		if in.Folder != nil {
			return errors.New("known project routing uses project_id and folder=null")
		}
		state := known[*in.ProjectID]
		if state == nil {
			return errors.New("managed project is not available")
		}
		for _, named := range repos {
			if named.mentioned {
				continue
			}
			if !sameMemberRepository(state.Repository, named.repo) && !slices.ContainsFunc(state.Members, func(member memberState) bool { return sameMemberRepository(member.Repository, named.repo) }) {
				return errors.New("the named repository does not match that managed project")
			}
		}
		return nil
	}
	if in.Folder == nil {
		if slices.ContainsFunc(repos, func(named namedRepository) bool { return !named.mentioned }) {
			return errors.New("this request names an existing Git repository; use its exact absolute path in folder")
		}
		if expectsExistingTarget(operatorText) {
			return errors.New("please specify the exact absolute path of the existing repository you want to change")
		}
		return nil
	}
	if len(repos) > 1 && *in.Folder != repos[0].repo.Folder {
		return errors.New("use the first named repository as the main folder")
	}

	_, err := namedTarget(repos, *in.Folder)
	return err
}

func sameMemberRepository(member, other workspace.Project) bool {
	return member.CommonDir != "" && member.CommonDir == other.CommonDir &&
		(member.CommonIdentity == "" || member.CommonIdentity == other.CommonIdentity)
}

func (e *Engine) sameRepository(states map[string]*projectState, repo workspace.Project, owner string) (*projectState, error) {
	for _, state := range states {
		candidates := []workspace.Project{state.Repository}
		for _, member := range state.Members {
			candidates = append(candidates, member.Repository)
		}
		hasCommon := slices.ContainsFunc(candidates, func(member workspace.Project) bool { return member.CommonDir == repo.CommonDir })
		if !hasCommon {
			continue
		}
		if state.RequesterID != owner || !slices.ContainsFunc(candidates, func(member workspace.Project) bool {
			return sameMemberRepository(member, repo) && member.CommonIdentity != ""
		}) {
			return nil, fmt.Errorf("%w: a project with an uncertain repository identity already exists", workspace.ErrStale)
		}
		return state, nil
	}
	return nil, nil
}

func (e *Engine) forwardIntake(ctx context.Context, message store.Message, state *projectState, text string) error {
	// An alias or intake replay must use the same durable client ID.
	if message.Skill != "" {
		text := strings.TrimSpace(message.Text)
		if text == "" {
			var err error
			text, err = e.cfg.Store.InvocationReply(ctx, message.Author.ID, message)
			if err != nil {
				return err
			}
		}
		if _, err := e.cfg.Store.ForwardInvocation(ctx, message.Author.ID, message.ID, state.ChannelID,
			"shop-forward-"+safeID(message.ID), text); err != nil {
			return err
		}
		return e.cfg.Store.MarkProjectInput(ctx, message.ID)
	}
	if _, err := e.cfg.Store.Send(ctx, message.Author.ID, store.SendInput{
		ClientID: "shop-forward-" + safeID(message.ID), ChannelID: state.ChannelID, Text: text,
	}); err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, message.ID)
}
