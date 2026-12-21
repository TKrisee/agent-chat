package workspace

import (
	"context"
	"strings"
)

// RecentCommitSubjects reads bounded local evidence without calling a remote or
// relying on the operator's Git configuration. It includes no patch contents.
func (m *Manager) RecentCommitSubjects(ctx context.Context, project Project) (string, error) {
	tip, err := m.InternalTip(ctx, project)
	if err != nil {
		return "", err
	}
	out, err := m.git(ctx, project.Folder, nil, "log", "-n", "16", "--no-notes",
		"--no-show-signature", "--no-color", "--format=%h %<(200,trunc)%s", tip, "--")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
