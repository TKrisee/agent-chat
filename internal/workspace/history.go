package workspace

import (
	"cmp"
	"context"
	"slices"
)

// History shows a project's history from its newest work on: the latest
// commits, what one commit changed, or what differs between two. With a path
// it is only what concerns that file or folder. It reads the project's own
// repository, whose settings no agent can write, and never a working copy's.
// What .env files hold stays out, as it does for the agents themselves.
func (m *Manager) History(ctx context.Context, p Project, commit, other, path string) (string, error) {
	const shown = 64 << 10
	tip, err := m.InternalTip(ctx, p)
	if err != nil {
		return "", err
	}
	from, err := m.resolve(ctx, p.Folder, cmp.Or(commit, tip))
	if err != nil {
		return "", err
	}
	args := []string{"log", "--max-count=50", "--date=short", "--format=%h %ad %s", from}
	switch {
	case other != "":
		to, err := m.resolve(ctx, p.Folder, other)
		if err != nil {
			return "", err
		}
		args = []string{"diff", from, to}
	case commit != "":
		args = []string{"show", "--date=short", "--format=%h %ad %s%n%b", from}
	}
	paths := []string{"--no-color", "--"}
	if path != "" {
		paths = append(paths, ":(literal)"+path)
	}
	if args[0] != "log" {
		args = append(args, "--stat", "--patch", "--no-ext-diff", "--no-textconv")
		paths = append(paths, ":(exclude,glob)**/.env*")
	}
	args = slices.Concat([]string{"--no-literal-pathspecs", "-c", "log.showSignature=false"}, args, paths)
	out, err := execGit(ctx, p.Folder, gitRun{limit: shown}, args...)
	return string(out), err
}
