package skills

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

var commitPattern = regexp.MustCompile(`^([a-f0-9]{40}|[a-f0-9]{64})$`)

type RefreshResult struct {
	Source        *store.SkillSource `json:"source,omitempty"`
	Refreshed     bool               `json:"refreshed"`
	NextRefreshAt string             `json:"nextRefreshAt,omitempty"`
	Note          string             `json:"note,omitempty"`
}

const refreshInterval = 24 * time.Hour

func (m *Manager) WakeSource(_ context.Context, source store.SkillSource) {
	go func() { _, _ = m.Refresh(m.ctx, source.ID) }()
}

func (m *Manager) Refresh(ctx context.Context, id string) (RefreshResult, error) {
	m.mu.Lock()
	source, err := m.db.SkillSource(ctx, id)
	if err != nil {
		m.mu.Unlock()
		return RefreshResult{}, err
	}
	last, _ := time.Parse(time.RFC3339, source.LastAttemptAt)
	now := time.Now().UTC()
	if m.refreshing[id] || (!last.IsZero() && now.Before(last.Add(refreshInterval))) {
		m.mu.Unlock()
		result := RefreshResult{Source: &source, Note: "Source refresh is limited to once per day."}
		if !last.IsZero() {
			result.NextRefreshAt = last.Add(refreshInterval).Format(time.RFC3339)
		}
		return result, nil
	}
	source.LastAttemptAt = now.Format(time.RFC3339)
	source.State = "pending"
	source.Note = ""
	if err := m.db.RecordSkillSource(ctx, source); err != nil {
		m.mu.Unlock()
		return RefreshResult{}, err
	}
	m.refreshing[id] = true
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.refreshing, id); m.mu.Unlock() }()

	fetch, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	commit, skills, folders, skipped, fetchErr := m.fetchSource(fetch, source)
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		return RefreshResult{}, ctx.Err()
	}
	source.LastAttemptAt = now.Format(time.RFC3339)
	if fetchErr != nil {
		source.State, source.Note = "failed", fetchErr.Error()
		if commit != "" {
			source.FetchedCommit = commit
			source.Skipped = skipped
		}
		if err := m.db.RecordSkillSource(ctx, source); err != nil {
			return RefreshResult{}, err
		}
		return RefreshResult{Source: &source, NextRefreshAt: now.Add(refreshInterval).Format(time.RFC3339), Note: source.Note}, nil
	}
	versions := make([]store.SkillVersionInput, 0, len(skills))
	for name, files := range skills {
		status := store.SkillStatus{ID: stableID("git:"+source.ID, name), SourceID: source.ID, SourceLabel: source.Label,
			SourceCommit: commit, State: "provisional", External: true}
		version, err := m.prepareVersion(status, files)
		if err != nil {
			return RefreshResult{}, err
		}
		versions = append(versions, version)
	}
	members := make(map[string]string)
	for name, folder := range folders {
		members[stableID("git:"+source.ID, name)] = folder
	}
	for id, folder := range source.Members {
		for _, failure := range skipped {
			if failure.Folder == folder {
				if _, exists := members[id]; !exists {
					members[id] = folder
				}
			}
		}
	}
	// Legacy sources had no path membership. Preserve prior eligible skills on the
	// first partial refresh, but never invent an origin folder.
	if len(skipped) > 0 {
		library, err := m.db.Skills(ctx)
		if err != nil {
			return RefreshResult{}, err
		}
		for _, item := range library.Skills {
			if source.Includes(item) && (source.Members == nil || source.Members[item.ID] == "") {
				if _, found := members[item.ID]; !found {
					members[item.ID] = ""
				}
			}
		}
	}
	source.Members, source.Skipped, source.ImportedCount = members, skipped, len(skills)
	source.FetchedCommit = commit
	source.Commit, source.RefreshedAt, source.State, source.Note = commit, now.Format(time.RFC3339), "ready", ""
	if err := m.db.CommitSkillSourceVersion(ctx, source, versions); err != nil {
		return RefreshResult{}, err
	}
	if err := m.reindex(ctx); err != nil {
		return RefreshResult{}, err
	}
	return RefreshResult{Source: &source, Refreshed: true, NextRefreshAt: now.Add(refreshInterval).Format(time.RFC3339)}, nil
}

func (m *Manager) RunRefresh(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		library, err := m.db.Skills(ctx)
		if err == nil {
			for _, source := range library.Sources {
				if ctx.Err() != nil {
					return
				}
				_, _ = m.Refresh(ctx, source.ID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Manager) fetchSource(ctx context.Context, source store.SkillSource) (string, map[string]skillFiles, map[string]string, []store.SkillSkip, error) {
	fail := func(msg string) (string, map[string]skillFiles, map[string]string, []store.SkillSkip, error) {
		return "", nil, nil, nil, errors.New(msg)
	}
	tmp, err := os.MkdirTemp(m.root, ".source-")
	if err != nil {
		return fail("Could not allocate space for the skill source.")
	}
	defer os.RemoveAll(tmp)
	repo := filepath.Join(tmp, "objects")
	revision := "HEAD"
	if source.Ref == "" {
		_, err = gitOutput(ctx, tmp, 1024, "clone", "--bare", "--depth=1", "--single-branch", "--no-tags", "--", source.URL, repo)
	} else {
		_, err = gitOutput(ctx, tmp, 1024, "init", "--bare", "--", repo)
		if err == nil {
			full := skillRefName(source.Ref, source.RefKind)
			if full == "" {
				return fail("Choose a branch or tag for the skill source.")
			}
			if _, err = gitOutput(ctx, repo, 1024, "check-ref-format", full); err != nil {
				return fail("The skill source ref is invalid.")
			}
			_, err = gitOutput(ctx, repo, 1024, "fetch", "--depth=1", "--no-tags", "--", source.URL, full)
		}
		revision = "FETCH_HEAD"
	}
	if err != nil {
		return fail("Could not fetch the selected skill source or ref. For a private repository, use an SSH URL with a loaded key.")
	}
	if err := checkSourceDisk(repo); err != nil {
		return fail("The repository exceeds the source size limit.")
	}
	tip, err := gitOutput(ctx, repo, 128, "rev-parse", "--verify", revision+"^{commit}")
	commit := strings.TrimSpace(string(tip))
	if err != nil || !commitPattern.MatchString(commit) {
		return fail("The selected ref does not resolve to a commit.")
	}
	skills, folders, skipped, err := readGitSkillFolder(ctx, repo, commit, source.Folder)
	return commit, skills, folders, skipped, err
}

func readGitSkills(ctx context.Context, repo, commit string) (string, map[string]skillFiles, error) {
	skills, _, _, err := readGitSkillFolder(ctx, repo, commit, "")
	return commit, skills, err
}

func readGitSkillFolder(ctx context.Context, repo, commit, base string) (map[string]skillFiles, map[string]string, []store.SkillSkip, error) {
	if !commitPattern.MatchString(commit) || (base != "" && !safePath(base)) {
		return nil, nil, nil, store.ErrInvalid
	}
	revision := commit
	if base != "" {
		revision += ":" + base
		kind, err := gitOutput(ctx, repo, 32, "cat-file", "-t", revision)
		if err != nil || strings.TrimSpace(string(kind)) != "tree" {
			return nil, nil, nil, errors.New("The selected folder does not exist as a tree at the fetched commit.")
		}
	}
	tree, err := gitOutput(ctx, repo, 4<<20, "ls-tree", "-r", "-z", revision)
	if err != nil {
		return nil, nil, nil, errors.New("Could not read the skill tree within source limits.")
	}
	type entry struct {
		name, oid string
		safe      bool
	}
	var entries []entry
	var folders []string
	for _, raw := range bytes.Split(tree, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		header, name, ok := strings.Cut(string(raw), "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 {
			return nil, nil, nil, store.ErrInvalid
		}
		safe := safePath(name) && fields[1] == "blob" && (fields[0] == "100644" || fields[0] == "100755") && commitPattern.MatchString(fields[2])
		entries = append(entries, entry{name, fields[2], safe})
		if path.Base(name) == "SKILL.md" {
			folders = append(folders, path.Dir(name))
		}
	}
	if len(folders) > 500 {
		return nil, nil, nil, errors.New("The source exceeds the 500 skill folder limit.")
	}
	folderSet := make(map[string]bool, len(folders))
	for _, folder := range folders {
		folderSet[folder] = true
	}
	buckets := map[string][]entry{}
	for _, entry := range entries {
		for folder := path.Dir(entry.name); ; folder = path.Dir(folder) {
			if folderSet[folder] {
				buckets[folder] = append(buckets[folder], entry)
				break
			}
			if folder == "." || folder == "/" {
				break
			}
		}
	}
	out := map[string]skillFiles{}
	paths := map[string]string{}
	skipped := []store.SkillSkip{}
	duplicates := map[string]bool{}
	remaining := int64(store.MaxAttachmentBytes)
	for _, folder := range folders {
		label := path.Join(base, folder)
		files := skillFiles{}
		reason := ""
		for _, entry := range buckets[folder] {
			relative := entry.name
			if folder != "." {
				relative = strings.TrimPrefix(relative, folder+"/")
			}
			if !entry.safe || !safePath(relative) {
				reason = "Unsafe file or link"
				break
			}
			if len(files) >= maxFiles {
				reason = "Too many files"
				break
			}
			rawSize, err := gitOutput(ctx, repo, 64, "cat-file", "-s", entry.oid)
			size, parseErr := strconv.ParseInt(strings.TrimSpace(string(rawSize)), 10, 64)
			if err != nil || parseErr != nil || size < 0 {
				reason = "Unreadable file"
				break
			}
			if size > int64(store.MaxAttachmentBytes) {
				reason = "File is too large"
				break
			}
			if size > remaining {
				return nil, nil, nil, errors.New("The source exceeds the total skill byte limit.")
			}
			data, err := gitOutput(ctx, repo, size, "cat-file", "blob", entry.oid)
			if err != nil {
				reason = "Unreadable file"
				break
			}
			remaining -= size
			files[relative] = data
		}
		name, _, err := metadata(files["SKILL.md"])
		if reason == "" && err != nil {
			reason = "Missing or invalid skill name or description"
		}
		if reason == "" && (duplicates[name] || out[name] != nil) {
			reason = "Duplicate skill name"
			if prior, ok := paths[name]; ok {
				skipped = append(skipped, store.SkillSkip{Folder: prior, Reason: reason})
				delete(paths, name)
				delete(out, name)
			}
			duplicates[name] = true
		}
		if reason != "" {
			skipped = append(skipped, store.SkillSkip{Folder: label, Reason: reason})
			continue
		}
		out[name], paths[name] = files, label
	}
	if len(out) == 0 {
		return nil, nil, skipped, errors.New("The selected folder contains no valid skills.")
	}
	return out, paths, skipped, nil
}

const maxSourceDisk = 64 << 20

func checkSourceDisk(repo string) error {
	var size int64
	return filepath.WalkDir(repo, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return store.ErrInvalid
		}
		size += info.Size()
		if size > maxSourceDisk {
			return store.ErrInvalid
		}
		return nil
	})
}

func gitOutput(ctx context.Context, dir string, limit int64, args ...string) ([]byte, error) {
	gitArgs := []string{"-c", "core.hooksPath=/dev/null", "-c", "protocol.file.allow=never", "-c", "protocol.ext.allow=never",
		"-c", "credential.interactive=never", "-c", "credential.helper=", "-c", "http.followRedirects=false"}
	gitArgs = append(gitArgs, args...)
	var cmd *exec.Cmd
	if len(args) > 0 && (args[0] == "clone" || args[0] == "fetch") {
		// POSIX shell file-size units are 512 bytes. Limit pack growth while Git
		// writes it, then check the aggregate before reading any objects.
		command := []string{"-c", `ulimit -f 131072 || exit 1; exec /usr/bin/git "$@"`, "agentchat-git"}
		cmd = exec.CommandContext(ctx, "/bin/sh", append(command, gitArgs...)...)
	} else {
		cmd = exec.CommandContext(ctx, "/usr/bin/git", gitArgs...)
	}

	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/usr/bin/false",
		"GIT_SSH_COMMAND=/usr/bin/ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -o ForwardAgent=no")
	stream, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stream, limit+1))
	if len(data) > int(limit) || readErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if len(data) > int(limit) {
		return nil, store.ErrInvalid
	}
	return data, errors.Join(readErr, waitErr)
}
