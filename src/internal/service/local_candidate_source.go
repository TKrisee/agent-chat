package service

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type localCandidateSource struct {
	Root     string   `json:"source_root"`
	Revision string   `json:"source_revision"`
	Paths    []string `json:"source_paths"`
}

var fullCandidateRevision = regexp.MustCompile(`^[a-f0-9]{40}$`)

func (source localCandidateSource) binding() (string, error) {
	if source.Root == "" && source.Revision == "" && len(source.Paths) == 0 {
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
	gitObjects := filepath.Join(root, ".git", "objects")
	physical, err := filepath.EvalSymlinks(gitObjects)
	if err != nil || physical != gitObjects {
		return "", fmt.Errorf("%w: source requires its own local Git object directory", errInvalid)
	}
	for _, rel := range []string{"info/alternates", "info/http-alternates"} {
		if _, err := os.Lstat(filepath.Join(gitObjects, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: source uses an external Git object store", errInvalid)
		}
	}
	holder, err := os.MkdirTemp(s.dir, "local-candidate-source-")
	if err != nil {
		return "", err
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(holder)
		}
	}()
	meta := filepath.Join(holder, "bare")
	output := filepath.Join(holder, "source")
	// Do not open the operator's Git repository configuration. Read the
	// already-local objects using app-owned, empty bare metadata.
	gitEnv := []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ATTR_NOSYSTEM=1"}
	init := exec.CommandContext(ctx, "git", "init", "--bare", "--template=", meta)
	init.Dir, init.Env = holder, gitEnv
	if err := init.Run(); err != nil {
		return "", fmt.Errorf("%w: local Git source reader is unavailable", errConflict)
	}
	gitEnv = append(gitEnv, "GIT_OBJECT_DIRECTORY="+gitObjects)
	typeCmd := exec.CommandContext(ctx, "git", "--git-dir", meta, "cat-file", "-t", source.Revision)
	typeCmd.Dir, typeCmd.Env = holder, gitEnv
	object, err := typeCmd.Output()
	if err != nil || string(object) != "commit\n" {
		return "", fmt.Errorf("%w: the exact commit object is not available in the selected checkout", errConflict)
	}
	args := []string{"--git-dir", meta, "--literal-pathspecs", "archive", "--format=tar", source.Revision, "--"}
	args = append(args, source.Paths...)
	archive := exec.CommandContext(ctx, "git", args...)
	archive.Dir, archive.Env = holder, gitEnv
	stream, err := archive.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err = archive.Start(); err != nil {
		return "", err
	}
	err = unpackLocalCandidateSource(output, tar.NewReader(stream))
	if err != nil {
		cancel()
	}
	wait := archive.Wait()
	if err != nil || wait != nil {
		return "", fmt.Errorf("%w: selected source paths could not be exported as a bounded regular-file snapshot", errConflict)
	}
	if err = os.RemoveAll(meta); err != nil {
		return "", err
	}
	success = true
	return output, nil
}

func unpackLocalCandidateSource(output string, archive *tar.Reader) error {
	if err := os.Mkdir(output, 0700); err != nil {
		return err
	}
	entries, files := 0, 0
	var total int64
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			if files == 0 {
				return errors.New("empty source export")
			}
			return nil
		}
		if err != nil {
			return err
		}
		entries++
		if entries > 20000 {
			return errors.New("oversized source export")
		}
		// Git records the commit identity in a global PAX metadata header.
		// It is not a source file and must never be materialized.
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimSuffix(header.Name, "/")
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
		if header.Typeflag != tar.TypeReg || header.Size < 0 || header.Size > 128<<20-total {
			return errors.New("unsupported or oversized source file")
		}
		files++
		total += header.Size
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
		if err != nil {
			return err
		}
		_, err = io.CopyN(file, archive, header.Size)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
}
