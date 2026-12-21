package skills

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

type SourceRef struct {
	URL      string   `json:"url"`
	Ref      string   `json:"ref,omitempty"`
	RefKind  string   `json:"refKind,omitempty"`
	RefKinds []string `json:"refKinds,omitempty"`
	Folder   string   `json:"folder,omitempty"`
}

func (m *Manager) ResolveSource(ctx context.Context, input SourceRef) (SourceRef, error) {
	raw := strings.TrimSpace(input.URL)
	target, err := store.ParseSkillSourceURL(raw)
	if err != nil {
		return SourceRef{}, err
	}

	result := input
	result.URL, result.RefKinds = raw, nil
	segments := strings.Split(strings.TrimPrefix(target.Path, "/"), "/")
	if target.Scheme != "https" || target.Host != "github.com" || len(segments) < 3 || segments[2] != "tree" {
		if err := ValidateSourceRef(result); err != nil {
			return SourceRef{}, err
		}
		return result, nil
	}
	if len(segments) < 4 || target.User != nil || !safePath(strings.Join(segments, "/")) {
		return SourceRef{}, store.ErrInvalid
	}
	result.URL = "https://github.com/" + segments[0] + "/" + segments[1]
	result.Ref = ""
	if err := ValidateSourceRef(SourceRef{URL: result.URL}); err != nil {
		return SourceRef{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rawRefs, err := gitOutput(ctx, m.root, 1<<20, "ls-remote", "--heads", "--tags", "--refs", "--", result.URL)
	if err != nil {
		return SourceRef{}, fmt.Errorf("could not list repository refs: %w", store.ErrInvalid)
	}
	suffix := strings.Join(segments[3:], "/")
	result.Ref, result.RefKinds = matchSourceRef(suffix, string(rawRefs))
	if result.Ref == "" {
		return SourceRef{}, fmt.Errorf("no branch or tag matches the folder link: %w", store.ErrNotFound)
	}
	result.Folder = strings.TrimPrefix(strings.TrimPrefix(suffix, result.Ref), "/")
	result.RefKind = ""
	if input.RefKind != "" && (input.Ref != result.Ref || input.Folder != result.Folder) {
		return SourceRef{}, fmt.Errorf("the folder link now resolves differently; check it again: %w", store.ErrInvalid)
	}
	for _, kind := range result.RefKinds {
		if input.RefKind == kind || len(result.RefKinds) == 1 {
			if input.RefKind != "" && input.RefKind != kind {
				break
			}
			result.RefKind = kind
			result.RefKinds = nil
			break
		}
	}
	if input.RefKind != "" && result.RefKind == "" {
		return SourceRef{}, store.ErrInvalid
	}
	return result, nil
}

func matchSourceRef(suffix, rows string) (string, []string) {
	result := SourceRef{}
	for _, line := range strings.Split(rows, "\n") {
		oid, full, ok := strings.Cut(line, "\t")
		if !ok || !commitPattern.MatchString(oid) {
			continue
		}
		kind := "head"
		ref, ok := strings.CutPrefix(full, "refs/heads/")
		if !ok {
			kind = "tag"
			ref, ok = strings.CutPrefix(full, "refs/tags/")
		}
		if !ok || (suffix != ref && !strings.HasPrefix(suffix, ref+"/")) {
			continue
		}
		if len(ref) > len(result.Ref) {
			result.Ref = ref
			result.RefKinds = nil
		}
		if ref == result.Ref {
			result.RefKinds = append(result.RefKinds, kind)
		}
	}
	return result.Ref, result.RefKinds
}

func skillRefName(ref, kind string) string {
	switch kind {
	case "head":
		return "refs/heads/" + ref
	case "tag":
		return "refs/tags/" + ref
	}
	return ""
}

func ValidateSourceRef(input SourceRef) error {
	if (input.Ref == "") != (input.RefKind == "") || (input.Folder != "" && !safePath(input.Folder)) {
		return store.ErrInvalid
	}
	if input.Ref != "" {
		full := skillRefName(input.Ref, input.RefKind)
		if full == "" || len(full) > 512 || strings.HasPrefix(input.Ref, "-") {
			return store.ErrInvalid
		}
		// Git-specific syntax is checked before invoking fetch.
		if strings.ContainsAny(input.Ref, " :~^?*[\\\x00\r\n") {
			return store.ErrInvalid
		}
	}
	return nil
}
