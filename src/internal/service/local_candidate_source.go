package service

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type localCandidateSource struct {
	Root       string                  `json:"source_root"`
	Revision   string                  `json:"source_revision"`
	Paths      []string                `json:"source_paths"`
	HydrateLFS bool                    `json:"hydrate_lfs,omitempty"`
	Submodules []candidatePinnedModule `json:"submodules,omitempty"`
}

type candidatePinnedModule struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
}

var fullCandidateRevision = regexp.MustCompile(`^[a-f0-9]{40}$`)

func (source localCandidateSource) binding() (string, error) {
	if source.Root == "" && source.Revision == "" && len(source.Paths) == 0 && !source.HydrateLFS && len(source.Submodules) == 0 {
		return "", nil
	}
	if !filepath.IsAbs(source.Root) || !fullCandidateRevision.MatchString(source.Revision) || len(source.Paths) == 0 || len(source.Paths) > 24 {
		return "", fmt.Errorf("%w: candidate source requires an absolute checkout, full commit SHA and selected tracked paths", errInvalid)
	}
	for _, name := range source.Paths {
		if !candidateSourcePath(name) || len(name) > 512 {
			return "", fmt.Errorf("%w: candidate source paths must be local tracked files or directories", errInvalid)
		}
	}
	if len(source.Submodules) > 4 || (len(source.Submodules) != 0 && !source.HydrateLFS) {
		return "", fmt.Errorf("%w: select up to four explicitly pinned submodules with local LFS hydration", errInvalid)
	}
	for i, module := range source.Submodules {
		if !candidateSourcePath(module.Path) || len(module.Path) > 512 || !fullCandidateRevision.MatchString(module.Revision) {
			return "", fmt.Errorf("%w: a submodule requires an exact local path and full commit SHA", errInvalid)
		}
		for _, other := range source.Submodules[:i] {
			if pathContains(filepath.FromSlash(module.Path), filepath.FromSlash(other.Path)) ||
				pathContains(filepath.FromSlash(other.Path), filepath.FromSlash(module.Path)) {
				return "", fmt.Errorf("%w: submodule paths must be distinct and non-nested", errInvalid)
			}
		}
	}
	encoded, err := json.Marshal(source)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func candidateSourcePath(name string) bool {
	if name == "." || name == "" || strings.ContainsAny(name, "\\\x00\r\n:") || path.Clean(name) != name || filepath.IsAbs(name) || !filepath.IsLocal(filepath.FromSlash(name)) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		switch strings.ToLower(part) {
		case ".git", ".ssh", ".codex", ".aws", ".env":
			return false
		}
	}
	return true
}

func pathContains(root, name string) bool {
	rel, err := filepath.Rel(root, name)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// Export tracked bytes from the selected commit only. The child never sees the
// host checkout, its Git config, refs, working files, or unrelated workspaces.
func (s *Service) exportLocalCandidateSource(ctx context.Context, source localCandidateSource) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	root, err := filepath.EvalSymlinks(source.Root)
	if err != nil || root != filepath.Clean(source.Root) {
		return "", fmt.Errorf("%w: choose the real local checkout path", errInvalid)
	}
	data, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return "", err
	}
	if pathContains(data, root) || pathContains(root, data) {
		return "", fmt.Errorf("%w: candidate source cannot use managed job storage", errInvalid)
	}
	budget := source.exportBudget()
	storage, prefix := s.dir, "local-candidate-source-"
	if source.HydrateLFS {
		storage, prefix = data, candidateHydratedPrefix
		var retained int64
		if err = s.db.QueryRow("SELECT COALESCE(sum(total_bytes),0) FROM local_candidate_source_manifests WHERE released=0").Scan(&retained); err != nil {
			return "", err
		}
		budget.remaining = min(budget.remaining, candidateHydratedLimit-retained)
		if budget.remaining <= 0 {
			return "", fmt.Errorf("%w: hydrated source storage is occupied by retained candidate work", errConflict)
		}
		if err = requireCandidateExportSpace(data, budget.remaining); err != nil {
			return "", err
		}
	}
	holder, err := os.MkdirTemp(storage, prefix)
	if err != nil {
		return "", err
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(holder)
		}
	}()
	if source.HydrateLFS {
		budget.audit, err = beginCandidateSourceAudit(holder, source)
		if err != nil {
			return "", err
		}
		defer budget.audit.file.Close()
	}
	output := filepath.Join(holder, "source")
	modules := make(map[string]string, len(source.Submodules))
	moduleNames := make(map[string]string, len(source.Submodules))
	for _, module := range source.Submodules {
		modules[module.Path] = module.Revision
	}
	if err = exportPinnedCandidateTree(ctx, holder, filepath.Join(root, ".git"), source.Revision, source.Paths,
		output, source.HydrateLFS, modules, moduleNames, &budget); err != nil {
		return "", err
	}
	for _, module := range source.Submodules {
		metadata := filepath.Join(root, ".git", "modules", filepath.FromSlash(moduleNames[module.Path]))
		budget.audit.prefix = module.Path
		dest := filepath.Join(output, filepath.FromSlash(module.Path))
		if err = exportPinnedCandidateTree(ctx, holder, metadata, module.Revision, nil, dest, true, nil, nil, &budget); err != nil {
			return "", fmt.Errorf("submodule %q: %w", module.Path, err)
		}
	}
	if source.HydrateLFS {
		if err = budget.audit.finish(holder); err != nil {
			return "", err
		}
		// Directory metadata is app-owned. Candidate workers receive only
		// read access for the life of this request.
		if err = setCandidateSourceDirectoryMode(output, 0500); err != nil {
			return "", err
		}
	}
	success = true
	return output, nil
}

type candidateSourceBudget struct {
	excludedModules          map[string]string
	excludedStandingMetadata string
	remaining                int64
	entries                  int
	audit                    *candidateSourceAudit
}

func (source localCandidateSource) exportBudget() candidateSourceBudget {
	switch {
	case len(source.Submodules) != 0:
		return candidateSourceBudget{remaining: 4 << 30}
	case source.HydrateLFS:
		return candidateSourceBudget{remaining: 1 << 30}
	default:
		return candidateSourceBudget{remaining: 128 << 20}
	}
}

func exportPinnedCandidateTree(ctx context.Context, holder, localMetadata, revision string, paths []string,
	output string, hydrate bool, modules, moduleNames map[string]string, budget *candidateSourceBudget) error {
	gitObjects := filepath.Join(localMetadata, "objects")
	physical, err := filepath.EvalSymlinks(gitObjects)
	if err != nil || physical != gitObjects {
		return fmt.Errorf("%w: source requires its own local Git object directory", errInvalid)
	}
	for _, rel := range []string{"info/alternates", "info/http-alternates"} {
		if _, err := os.Lstat(filepath.Join(gitObjects, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: source uses an external Git object store", errInvalid)
		}
	}
	if hydrate {
		if err = validateCandidateGitObjects(gitObjects); err != nil {
			return err
		}
	}
	meta, err := os.MkdirTemp(holder, "bare-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(meta)
	// Use empty app-owned metadata, not the operator checkout's config,
	// remotes, hooks, refs, replacement objects or credentials.
	gitEnv := []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ATTR_NOSYSTEM=1"}
	init := exec.CommandContext(ctx, "git", "init", "--bare", "--template=", meta)
	init.Dir, init.Env = holder, gitEnv
	if err := init.Run(); err != nil {
		return fmt.Errorf("%w: local Git source reader is unavailable", errConflict)
	}
	gitEnv = append(gitEnv, "GIT_OBJECT_DIRECTORY="+gitObjects)
	typeCmd := exec.CommandContext(ctx, "git", "--git-dir", meta, "cat-file", "-t", revision)
	typeCmd.Dir, typeCmd.Env = holder, gitEnv
	object, err := typeCmd.Output()
	if err != nil || string(object) != "commit\n" {
		return fmt.Errorf("%w: the exact commit object is not available in the selected checkout", errConflict)
	}
	var lfs *candidateLFS
	var expectedFiles map[string]string
	if hydrate {
		if budget.excludedModules != nil {
			expectedFiles, err = verifiedStandingGitTree(ctx, holder, meta, gitEnv, revision, budget.excludedModules, &budget.excludedStandingMetadata)
			if err != nil {
				return fmt.Errorf("%w: %v", errConflict, err)
			}
		} else {
			args := []string{"--git-dir", meta, "--literal-pathspecs", "ls-tree", "-r", "-z", revision, "--"}
			treeCtx, cancelTree := context.WithCancel(ctx)
			defer cancelTree()
			tree := exec.CommandContext(treeCtx, "git", append(args, paths...)...)
			tree.Dir, tree.Env = holder, gitEnv
			selected, err := tree.StdoutPipe()
			if err != nil {
				return err
			}
			if err = tree.Start(); err != nil {
				return err
			}
			var invalid error
			expectedFiles, invalid = validateHydratedCandidateTree(selected, modules)
			if invalid != nil {
				cancelTree()
			}
			wait := tree.Wait()
			if invalid != nil {
				return fmt.Errorf("%w: %v", errConflict, invalid)
			}
			if wait != nil {
				return fmt.Errorf("%w: selected Git tree is unavailable locally", errConflict)
			}
		}
		if budget.excludedStandingMetadata != "" {
			if _, err := fmt.Fprintf(budget.audit.out, "runtime-metadata\t%q\t%s\n", standingRuntimeMetadata, budget.excludedStandingMetadata); err != nil {
				return err
			}
		}
		if budget.excludedModules != nil {
			names := make([]string, 0, len(budget.excludedModules))
			for name := range budget.excludedModules {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				if _, err := fmt.Fprintf(budget.audit.out, "module\t%q\t%s\n", name, budget.excludedModules[name]); err != nil {
					return err
				}
			}
		}
		if len(modules) != 0 {
			if err = readCandidateModuleNames(ctx, holder, meta, gitEnv, revision, modules, moduleNames); err != nil {
				return err
			}
		}
		lfs = &candidateLFS{path: filepath.Join(localMetadata, "lfs", "objects"), hydrated: map[string]string{}, independentFiles: budget.excludedModules != nil}
		defer lfs.close()
	}
	args := []string{"--git-dir", meta, "--literal-pathspecs", "archive", "--format=tar", revision, "--"}
	archiveCtx, cancelArchive := context.WithCancel(ctx)
	defer cancelArchive()
	archive := exec.CommandContext(archiveCtx, "git", append(args, paths...)...)
	archive.Dir, archive.Env = holder, gitEnv
	stream, err := archive.StdoutPipe()
	if err != nil {
		return err
	}
	if err = archive.Start(); err != nil {
		return err
	}
	err = unpackLocalCandidateTree(output, tar.NewReader(stream), lfs, budget, expectedFiles)
	if err != nil {
		cancelArchive()
	}
	wait := archive.Wait()
	if err != nil && hydrate {
		return fmt.Errorf("%w: %v", errConflict, err)
	}
	if err != nil || wait != nil {
		return fmt.Errorf("%w: selected source paths could not be exported as a bounded regular-file snapshot", errConflict)
	}
	return nil
}

func unpackLocalCandidateSource(output string, archive *tar.Reader) error {
	budget := (localCandidateSource{}).exportBudget()
	return unpackLocalCandidateTree(output, archive, nil, &budget, nil)
}

func unpackLocalCandidateTree(output string, archive *tar.Reader, lfs *candidateLFS, budget *candidateSourceBudget, expected map[string]string) error {
	if err := os.MkdirAll(output, 0700); err != nil {
		return err
	}
	files := 0
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			if expected != nil && len(expected) != 0 {
				return errors.New("Git archive omitted selected tracked source files")
			}
			if files == 0 && expected == nil {
				return errors.New("empty source export")
			}
			return nil
		}
		if err != nil {
			return err
		}
		budget.entries++
		if budget.entries > 20000 {
			return errors.New("oversized source export")
		}
		// Git records the commit identity in a global PAX metadata header.
		// It is not a source file and must never be materialized.
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimSuffix(header.Name, "/")
		if budget.excludedStandingMetadata != "" && (name == standingRuntimeMetadata || strings.HasPrefix(name, standingRuntimeMetadata+"/")) {
			continue
		}
		if !candidateSourcePath(name) {
			return errors.New("invalid source path")
		}
		target := filepath.Join(output, filepath.FromSlash(name))
		if header.Typeflag == tar.TypeDir {
			if err = os.MkdirAll(target, 0700); err != nil {
				return err
			}
			continue
		}
		if header.Typeflag != tar.TypeReg || header.Size < 0 {
			return errors.New("unsupported source file type")
		}
		var payload io.Reader = archive
		var blob hash.Hash
		size := header.Size
		oid := expected[name]
		if expected != nil {
			if oid == "" {
				return fmt.Errorf("Git archive returned unexpected source path %q", name)
			}
			delete(expected, name)
			// Git uses SHA-1 blob object IDs for these pinned commit trees.
			blob = sha1.New()
			fmt.Fprintf(blob, "blob %d\x00", header.Size)
			payload = io.TeeReader(archive, blob)
		}
		var pointer candidateLFSPointer
		var hydrate bool
		if lfs != nil {
			// A pointer is tiny. Inspect only a bounded prefix, then replay
			// it unchanged when the source is an ordinary Git blob.
			prefix, err := io.ReadAll(io.LimitReader(payload, 1025))
			if err != nil {
				return err
			}
			pointer, hydrate, err = parseCandidateLFSPointer(prefix)
			if err != nil {
				return fmt.Errorf("source %q: %w", name, err)
			}
			if hydrate {
				if header.Size > 1024 {
					return fmt.Errorf("source %q has an oversized Git LFS pointer", name)
				}
				if blob != nil && hex.EncodeToString(blob.Sum(nil)) != oid {
					return fmt.Errorf("source %q differs from its pinned Git blob", name)
				}
				size = pointer.size
			} else {
				payload = io.MultiReader(bytes.NewReader(prefix), payload)
			}
		}
		if size > budget.remaining {
			return errors.New("candidate source exceeds the aggregate expanded byte limit")
		}
		if budget.excludedModules != nil {
			available, err := candidateSourceFreeSpace(output, size)
			if err != nil {
				return err
			}
			if available < size {
				return errors.New("standing source would exceed local storage available after the work reserve")
			}
		}
		files++
		budget.remaining -= size
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		if hydrate {
			if err = lfs.stage(pointer, target); err != nil {
				return fmt.Errorf("source %q, LFS object %s: %w", name, pointer.oid, err)
			}
			if budget.audit != nil {
				if err = budget.audit.record(name, oid, pointer.oid, size); err != nil {
					return err
				}
			}
			continue
		}
		file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
		if err != nil {
			return err
		}
		var dst io.Writer = file
		var digest hash.Hash
		if budget.audit != nil {
			digest = sha256.New()
			dst = io.MultiWriter(file, digest)
		}
		_, err = io.CopyN(dst, payload, size)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
		if blob != nil && hex.EncodeToString(blob.Sum(nil)) != oid {
			return fmt.Errorf("source %q differs from its pinned Git blob", name)
		}
		if budget.audit != nil {
			if err = budget.audit.record(name, oid, hex.EncodeToString(digest.Sum(nil)), size); err != nil {
				return err
			}
		}
	}
}

func setCandidateSourceDirectoryMode(export string, mode os.FileMode) error {
	return filepath.WalkDir(export, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.Chmod(name, mode)
		}
		return nil
	})
}

func discardLocalCandidateExport(export string) error {
	// Restore write access only for the uncommitted export this request owns.
	if err := setCandidateSourceDirectoryMode(export, 0700); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.RemoveAll(filepath.Dir(export))
}
