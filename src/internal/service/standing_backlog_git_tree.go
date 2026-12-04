package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"strconv"
	"strings"
)

// Git's object lookup can read corrupt bytes under a correctly named file.
// Independently verify the root commit and every reachable tree hash, then
// use only these verified file names and blob IDs to check the archive.
const standingRuntimeMetadata = ".codex"

func verifiedStandingGitTree(ctx context.Context, holder, metadata string, env []string, revision string, excluded map[string]string, excludedMetadata *string) (_ map[string]string, err error) {
	proc := exec.CommandContext(ctx, "git", "--git-dir", metadata, "cat-file", "--batch")
	proc.Dir, proc.Env = holder, env
	requests, err := proc.StdinPipe()
	if err != nil {
		return nil, err
	}
	responses, err := proc.StdoutPipe()
	if err != nil {
		requests.Close()
		return nil, err
	}
	if err = proc.Start(); err != nil {
		requests.Close()
		responses.Close()
		return nil, err
	}
	defer func() {
		_ = requests.Close()
		if err != nil {
			_ = proc.Process.Kill()
		}
		err = errors.Join(err, proc.Wait())
	}()
	stream := bufio.NewReader(responses)
	read := func(oid, kind string, max int64) ([]byte, error) {
		if _, err := io.WriteString(requests, oid+"\n"); err != nil {
			return nil, err
		}
		header, err := stream.ReadSlice('\n')
		if err != nil {
			return nil, err
		}
		fields := strings.Fields(string(header))
		if len(fields) != 3 || fields[0] != oid || fields[1] != kind {
			return nil, errors.New("required Git object is unavailable or has the wrong type")
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 || size > max {
			return nil, errors.New("required Git metadata exceeds the verification limit")
		}
		data := make([]byte, size)
		if _, err = io.ReadFull(stream, data); err != nil {
			return nil, err
		}
		end, err := stream.ReadByte()
		if err != nil || end != '\n' {
			return nil, errors.New("invalid Git object stream")
		}
		digest := sha1.New()
		fmt.Fprintf(digest, "%s %d\x00", kind, size)
		digest.Write(data)
		if hex.EncodeToString(digest.Sum(nil)) != oid {
			return nil, fmt.Errorf("pinned %s object failed content verification", kind)
		}
		return data, nil
	}
	commit, err := read(revision, "commit", 2<<20)
	if err != nil {
		return nil, err
	}
	first, _, ok := bytes.Cut(commit, []byte{'\n'})
	tree, treeLine := strings.CutPrefix(string(first), "tree ")
	if !ok || !treeLine || !fullCandidateRevision.MatchString(tree) {
		return nil, errors.New("the pinned commit has no valid root tree")
	}
	type subtree struct{ prefix, oid string }
	stack := []subtree{{oid: tree}}
	files := map[string]string{}
	seen := map[string]bool{}
	remaining := int64(128 << 20)
	for entries := 0; len(stack) > 0; {
		next := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		data, err := read(next.oid, "tree", min(remaining, 8<<20))
		if err != nil {
			return nil, err
		}
		remaining -= int64(len(data))
		for len(data) > 0 {
			entries++
			if entries > 20000 {
				return nil, errors.New("pinned tree exceeds the entry limit")
			}
			record, rest, ok := bytes.Cut(data, []byte{0})
			if !ok || len(rest) < 20 {
				return nil, errors.New("invalid pinned Git tree record")
			}
			mode, element, ok := strings.Cut(string(record), " ")
			omitMetadata := next.prefix == "" && element == standingRuntimeMetadata && (mode == "40000" || mode == "040000")
			if !ok || strings.Contains(element, "/") || (!omitMetadata && !candidateSourcePath(element)) {
				return nil, errors.New("invalid pinned Git tree name")
			}
			name := path.Join(next.prefix, element)
			if seen[name] || len(name) > 4096 {
				return nil, errors.New("duplicate or oversized pinned Git path")
			}
			seen[name] = true
			oid := hex.EncodeToString(rest[:20])
			data = rest[20:]
			if omitMetadata {
				// The verified parent tree pins the omitted subtree ID. Do not
				// traverse or expose project-controlled runtime configuration.
				*excludedMetadata = oid
				continue
			}
			switch mode {
			case "100644", "100755":
				files[name] = oid
			case "40000", "040000":
				stack = append(stack, subtree{prefix: name, oid: oid})
			case "160000":
				excluded[name] = oid
			default:
				return nil, fmt.Errorf("pinned source contains a link or unsupported Git entry at %q", name)
			}
		}
	}
	if len(files) == 0 {
		return nil, errors.New("pinned repository snapshot has no regular files")
	}
	return files, nil
}
