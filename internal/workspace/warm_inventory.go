package workspace

import (
	"context"
	"strings"
)

// WarmDirectoryCandidates lists the folders Git ignores in the project, so
// the Lead can pick build caches to copy into worker copies.
func (m *Manager) WarmDirectoryCandidates(ctx context.Context, project Project) []string {
	if m == nil || project.Folder == "" {
		return nil
	}
	out, err := m.git(ctx, project.Folder, nil, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return nil
	}
	var paths []string
	for _, entry := range splitNUL(out) {
		if dir, ok := strings.CutSuffix(entry, "/"); ok && dir != FinishedFolder {
			paths = append(paths, dir)
		}
	}
	return paths[:min(len(paths), 24)]
}
