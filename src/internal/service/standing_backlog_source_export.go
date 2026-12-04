package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const standingBacklogSourcePrefix = "standing-backlog-source-"

var standingRepositoryID = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type standingSourceExport struct {
	root, manifest, excluded string
	total                    int64
	count                    int
}

func standingRemoteIdentity(remote string) string {
	remote = strings.TrimSpace(remote)
	switch {
	case strings.HasPrefix(remote, "https://"):
		remote = strings.TrimPrefix(remote, "https://")
	case strings.HasPrefix(remote, "ssh://git@"):
		remote = strings.TrimPrefix(remote, "ssh://git@")
	case strings.HasPrefix(remote, "git@"):
		remote = strings.Replace(strings.TrimPrefix(remote, "git@"), ":", "/", 1)
	default:
		return ""
	}
	remote = strings.TrimSuffix(strings.TrimSuffix(remote, "/"), ".git")
	if !standingRepositoryID.MatchString(remote) {
		return ""
	}
	return "https://" + remote
}

func (s *Service) exportStandingSource(ctx context.Context, checkout, repository, revision string) (out standingSourceExport, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	data, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return out, err
	}
	checkoutActual, err := filepath.EvalSymlinks(checkout)
	if err != nil || checkoutActual != checkout || pathContains(data, checkout) || pathContains(checkout, data) {
		return out, fmt.Errorf("%w: choose a separate canonical acquisition checkout", errInvalid)
	}
	metadata := filepath.Join(checkout, ".git")
	physical, err := filepath.EvalSymlinks(metadata)
	if err != nil || physical != metadata {
		return out, fmt.Errorf("%w: acquisition checkout needs its own Git metadata", errInvalid)
	}
	cfg := filepath.Join(metadata, "config")
	if st, err := os.Lstat(cfg); err != nil || !isSingleLinkRetainedFile(st) {
		return out, fmt.Errorf("%w: acquisition origin configuration is unavailable or linked", errInvalid)
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1"}
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = checkout, env
		raw, err := cmd.Output()
		return strings.TrimSpace(string(raw)), err
	}
	remote, err := git("config", "--no-includes", "--file", cfg, "--get-all", "remote.origin.url")
	if err != nil || standingRemoteIdentity(remote) != repository {
		return out, fmt.Errorf("%w: acquisition origin does not match the authorized repository", errConflict)
	}
	main, err := readStandingOriginMain(metadata)
	if err != nil || main != revision {
		return out, fmt.Errorf("%w: acquired origin/main does not match the authorized revision", errConflict)
	}
	const maximum = 4 << 30
	var retained int64
	if err = s.db.QueryRow("SELECT COALESCE(sum(total_bytes),0) FROM standing_backlog_sources").Scan(&retained); err != nil {
		return out, err
	}
	budget := candidateSourceBudget{remaining: min(int64(maximum), candidateHydratedLimit-retained), excludedModules: make(map[string]string)}
	if budget.remaining <= 0 {
		return out, fmt.Errorf("%w: retained standing-source storage reaches its configured bound", errConflict)
	}
	budget.remaining, err = candidateSourceFreeSpace(data, budget.remaining)
	if err != nil {
		return out, err
	}
	if budget.remaining == 0 {
		return out, fmt.Errorf("%w: there is no disk space available for source export after the work reserve", errConflict)
	}

	holder, err := os.MkdirTemp(data, standingBacklogSourcePrefix)
	if err != nil {
		return out, err
	}
	defer func() {
		if err != nil {
			_ = discardStandingSource(holder)
		}
	}()
	budget.audit, err = beginCandidateSourceAudit(holder, localCandidateSource{Revision: revision})
	if err != nil {
		return out, err
	}
	defer budget.audit.file.Close()
	root := filepath.Join(holder, "source")
	if err = exportPinnedCandidateTree(ctx, holder, metadata, revision, nil, root, true, nil, nil, &budget); err != nil {
		return out, err
	}
	if err = pruneStandingEmptyDirectories(root); err != nil {
		return out, err
	}
	if err = budget.audit.finish(holder); err != nil {
		return out, err
	}
	if err = setCandidateSourceDirectoryMode(root, 0500); err != nil {
		return out, err
	}
	manifest := fmt.Sprintf("%x", budget.audit.digest.Sum(nil))
	out = standingSourceExport{root: root, manifest: manifest, count: budget.audit.count, total: budget.audit.bytes}
	excluded, err := standingSourceModules(holder, manifest)
	if err != nil {
		return out, err
	}
	out.excluded = strings.Join(excluded, "\n")
	return out, nil
}

func readStandingOriginMain(metadata string) (string, error) {
	const remoteMain = "refs/remotes/origin/main"
	root, err := os.OpenRoot(metadata)
	if err != nil {
		return "", err
	}
	defer root.Close()
	for _, rel := range []string{"refs", "refs/remotes", "refs/remotes/origin"} {
		info, err := root.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil || !info.IsDir() {
			return "", errors.New("acquired main ref directory is linked or unavailable")
		}
	}
	f, err := openRetainedCheckoutFile(root, remoteMain)
	if err == nil {
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, 50))
		revision := strings.TrimSuffix(string(raw), "\n")
		if err != nil || !fullCandidateRevision.MatchString(revision) {
			return "", errors.New("acquired main ref is invalid")
		}
		return revision, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	packed, err := openRetainedCheckoutFile(root, "packed-refs")
	if err != nil {
		return "", err
	}
	defer packed.Close()
	info, err := packed.Stat()
	if err != nil || info.Size() > 8<<20 {
		return "", errors.New("acquired packed refs exceed the inspection limit")
	}
	var revision string
	scan := bufio.NewScanner(packed)
	for scan.Scan() {
		sha, name, ok := strings.Cut(scan.Text(), " ")
		if !ok || name != remoteMain {
			continue
		}
		if revision != "" || !fullCandidateRevision.MatchString(sha) {
			return "", errors.New("acquired main ref is ambiguous or invalid")
		}
		revision = sha
	}
	if err = scan.Err(); err != nil {
		return "", err
	}
	if revision == "" {
		return "", errors.New("acquired origin/main is unavailable")
	}
	return revision, nil
}

// A Git archive may contain empty directories for gitlinks. None
// belongs in the manifest or becomes a fake materialized module.
func pruneStandingEmptyDirectories(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if err := pruneStandingEmptyDirectories(path); err != nil {
			return err
		}
		files, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			if err = os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func standingSourceModules(holder, digest string) ([]string, error) {
	data, err := readRetainedBaseManifest(holder, digest)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[0] != "module" {
			continue
		}
		path, err := strconv.Unquote(fields[1])
		if err != nil || !candidateSourcePath(path) || !fullCandidateRevision.MatchString(fields[2]) {
			return nil, errors.New("invalid excluded module in standing source manifest")
		}
		names = append(names, path+" @ "+fields[2])
	}
	return names, nil
}

func discardStandingSource(holder string) error {
	if !strings.HasPrefix(filepath.Base(holder), standingBacklogSourcePrefix) {
		return errors.New("invalid standing source holder")
	}
	root := filepath.Join(holder, "source")
	if _, err := os.Lstat(root); err == nil {
		if err = setCandidateSourceDirectoryMode(root, 0700); err != nil {
			return err
		}
	}
	return os.RemoveAll(holder)
}
