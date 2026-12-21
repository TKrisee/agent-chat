package workspace

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type boundedGitOutput struct {
	bytes.Buffer
	remaining int
	truncated bool
}

func (b *boundedGitOutput) Write(p []byte) (int, error) {
	if len(p) <= b.remaining {
		n, err := b.Buffer.Write(p)
		b.remaining -= n
		return n, err
	}
	n, _ := b.Buffer.Write(p[:b.remaining])
	b.remaining = 0
	b.truncated = true
	return n, io.ErrShortWrite
}

// ConsultEvidence reads only the two frozen Git objects. It never uses live
// worktree files, Git diff helpers, or text conversion.
func (m *Manager) ConsultEvidence(ctx context.Context, project Project, base, commit string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if !objectID.MatchString(base) || !objectID.MatchString(commit) {
		return "", ErrUnsafe
	}
	if err := m.verifyProject(ctx, project); err != nil {
		return "", err
	}
	const limit = 24
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames"}
	stats, err := m.gitBounded(ctx, project.Folder, "", nil, 6<<10, append(append([]string{}, args...), "--numstat", "-z", base, commit, "--")...)
	if err != nil {
		return "", err
	}
	var evidence strings.Builder
	evidence.WriteString("Changed files (up to 24):\n")
	records := strings.Split(string(stats), "\x00")
	var textPaths []string
	count := 0
	omitted := false
	for _, record := range records {
		if record == "" {
			continue
		}
		additions, rest, ok := strings.Cut(record, "\t")
		deletions, path, complete := strings.Cut(rest, "\t")
		if !ok || !complete || strings.Contains(record, "[patch truncated]") || count == limit || evidence.Len() >= 4<<10 {
			omitted = true
			break
		}
		count++
		if len(path) > 512 {
			fmt.Fprintln(&evidence, "- [long path omitted]")
			omitted = true
			continue
		}
		if additions == "-" || deletions == "-" {
			fmt.Fprintf(&evidence, "- %q (binary content omitted)\n", path)
			continue
		}
		fmt.Fprintf(&evidence, "- %q (+%s / -%s)\n", path, additions, deletions)
		textPaths = append(textPaths, path)
	}
	if count == 0 {
		evidence.WriteString("- No changed files listed.\n")
	}
	if omitted {
		evidence.WriteString("[Additional changed-file entries omitted.]\n")
	}
	evidence.WriteString("\nFrozen text patch (up to 20 KiB; unchanged content omitted):\n")
	if len(textPaths) != 0 {
		patch, err := m.gitBounded(ctx, project.Folder, "", nil, (20<<10)-len("\n[patch truncated]"), append(append(args, "--unified=5", base, commit, "--"), textPaths...)...)
		if err != nil {
			return "", err
		}
		if !utf8.Valid(patch) || strings.ContainsFunc(string(patch), func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' }) {
			evidence.WriteString("[Patch omitted because it contains non-text data.]")
		} else {
			evidence.Write(patch)
		}
	}
	return evidence.String(), nil
}
