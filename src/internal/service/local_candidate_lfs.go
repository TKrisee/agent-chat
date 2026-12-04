package service

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const candidateLFSPointerVersion = "version https://git-lfs.github.com/spec/v1\n"

var candidateLFSPointerPattern = regexp.MustCompile(`\Aversion https://git-lfs.github.com/spec/v1\noid sha256:([a-f0-9]{64})\nsize (0|[1-9][0-9]*)\n?\z`)

type candidateLFSPointer struct {
	oid  string
	size int64
}

func parseCandidateLFSPointer(data []byte) (candidateLFSPointer, bool, error) {
	if !strings.HasPrefix(string(data), "version https://git-lfs.github.com/spec/") &&
		!strings.HasPrefix(string(data), "version https://hawser.github.com/spec/") {
		return candidateLFSPointer{}, false, nil
	}
	match := candidateLFSPointerPattern.FindSubmatch(data)
	if match == nil {
		return candidateLFSPointer{}, true, errors.New("unsupported Git LFS pointer format")
	}
	size, err := strconv.ParseInt(string(match[2]), 10, 64)
	if err != nil {
		return candidateLFSPointer{}, true, errors.New("invalid Git LFS object size")
	}
	return candidateLFSPointer{oid: string(match[1]), size: size}, true, nil
}

type candidateLFS struct {
	path             string
	root             *os.Root
	hydrated         map[string]string
	independentFiles bool
}

func (lfs *candidateLFS) close() {
	if lfs.root != nil {
		_ = lfs.root.Close()
	}
}

func (lfs *candidateLFS) openObject(pointer candidateLFSPointer) (*os.File, error) {
	if lfs.root == nil {
		physical, err := filepath.EvalSymlinks(lfs.path)
		if err != nil || physical != lfs.path {
			return nil, errors.New("canonical local Git LFS storage is unavailable or linked")
		}
		lfs.root, err = os.OpenRoot(lfs.path)
		if err != nil {
			return nil, err
		}
	}
	first, second := pointer.oid[:2], filepath.Join(pointer.oid[:2], pointer.oid[2:4])
	for _, dir := range []string{first, second} {
		st, err := lfs.root.Lstat(dir)
		if err != nil || !st.IsDir() {
			return nil, errors.New("local Git LFS object directory is missing or linked")
		}
	}
	name := filepath.Join(second, pointer.oid)
	info, err := lfs.root.Lstat(name)
	if err != nil {
		return nil, errors.New("local Git LFS object is missing")
	}
	if !info.Mode().IsRegular() || info.Size() != pointer.size {
		return nil, errors.New("local Git LFS object is linked or has the wrong size")
	}
	object, err := lfs.root.Open(name)
	if err != nil {
		return nil, err
	}
	actual, err := object.Stat()
	if err != nil || !os.SameFile(info, actual) || actual.Size() != pointer.size {
		object.Close()
		return nil, errors.New("local Git LFS object changed during export")
	}
	return object, nil
}

func (lfs *candidateLFS) stage(pointer candidateLFSPointer, target string) error {
	if previous := lfs.hydrated[pointer.oid]; previous != "" && !lfs.independentFiles {
		info, err := os.Lstat(previous)
		if err != nil || !info.Mode().IsRegular() || info.Size() != pointer.size {
			return errors.New("conflicting sizes for the same Git LFS object")
		}
		// Share only bytes already copied and verified inside this export,
		// never a hard link back into the original repository's object store.
		return os.Link(previous, target)
	}
	object, err := lfs.openObject(pointer)
	if err != nil {
		return err
	}
	defer object.Close()
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
	if err != nil {
		return err
	}
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, digest), io.LimitReader(object, pointer.size+1))
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if size != pointer.size || hex.EncodeToString(digest.Sum(nil)) != pointer.oid {
		return errors.New("local Git LFS object failed SHA-256 or size validation")
	}
	lfs.hydrated[pointer.oid] = target
	return nil
}

// git archive treats a gitlink as an empty directory. Check the original
// selected tree entries before running it so no requested component vanishes.
func validateHydratedCandidateTree(reader io.Reader, modules map[string]string) (map[string]string, error) {
	entries := bufio.NewReaderSize(reader, 32<<10)
	found := make(map[string]bool, len(modules))
	files := map[string]string{}
	for count := 0; ; count++ {
		record, err := entries.ReadSlice(0)
		if errors.Is(err, io.EOF) && len(record) == 0 && count > 0 {
			for selected := range modules {
				if !found[selected] {
					return nil, fmt.Errorf("explicit submodule %q is not selected by the pinned parent paths", selected)
				}
			}
			return files, nil
		}
		if err != nil || count >= 20000 {
			return nil, errors.New("invalid, empty or oversized selected Git tree")
		}
		meta, name, ok := strings.Cut(strings.TrimSuffix(string(record), "\x00"), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || !candidateSourcePath(name) {
			return nil, errors.New("invalid source path in selected Git tree")
		}
		switch fields[0] {
		case "100644", "100755":
			if fields[1] != "blob" || !fullCandidateRevision.MatchString(fields[2]) {
				return nil, errors.New("selected source contains an invalid Git blob")
			}
			files[name] = fields[2]
		case "160000":
			if fields[1] != "commit" || modules[name] != fields[2] || !fullCandidateRevision.MatchString(fields[2]) {
				return nil, fmt.Errorf("selected source contains submodule %q at %s; explicitly pin that exact module or select other paths", name, fields[2])
			}
			found[name] = true
		default:
			return nil, fmt.Errorf("selected source contains a link or unsupported Git entry at %q", name)
		}
	}
}

// A local object store may not link individual pack or loose objects outside
// the authenticated source. Git runs only after this bounded metadata check.
func validateCandidateGitObjects(root string) error {
	entries := 0
	return filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		entries++
		if entries > 250000 {
			return fmt.Errorf("%w: local Git object store exceeds the inspection limit", errConflict)
		}
		if d.Type()&os.ModeSymlink != 0 || (!d.IsDir() && !d.Type().IsRegular()) {
			return fmt.Errorf("%w: local Git object store contains a link or unsupported entry", errConflict)
		}
		return nil
	})
}
