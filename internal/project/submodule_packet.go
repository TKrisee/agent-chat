package project

import (
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/workspace"
)

// workerSubmoduleContext names the project's submodules and what the part may
// do in each.
func workerSubmoduleContext(tree workspace.Worktree, part partSpec) string {
	if len(tree.Project.Submodules) == 0 {
		return ""
	}
	var lines []string
	for _, child := range tree.Project.Submodules {
		access := "not in your copy"
		switch {
		case slices.Contains(part.Submodules, child.Path):
			access = "yours to change"
		case slices.Contains(part.ReadSubmodules, child.Path):
			access = "read only"
		}
		lines = append(lines, child.Path+" ("+access+")")
	}
	return "\nSubmodules: " + strings.Join(lines, ", ") +
		". Only the app adds submodules. If the assignment needs one that isn't in your copy, report it as blocked and name its path."
}
