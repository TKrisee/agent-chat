package project

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type workerAttachment struct {
	RelativePath string `json:"relative_path"`
	DisplayName  string `json:"display_name"`
}

type generatedImageKey struct{}

type generatedImageCapture struct {
	paths   *[]string
	digests map[string][32]byte
}

func withGeneratedImages(ctx context.Context, paths *[]string, digests map[string][32]byte) context.Context {
	return context.WithValue(ctx, generatedImageKey{}, generatedImageCapture{paths, digests})
}

func recordGeneratedImages(ctx context.Context, paths []string, digests map[string][32]byte) {
	capture, ok := ctx.Value(generatedImageKey{}).(generatedImageCapture)
	if !ok {
		return
	}
	for _, path := range paths {
		if digest, exists := digests[path]; exists && !slices.Contains(*capture.paths, path) {
			*capture.paths = append(*capture.paths, path)
			capture.digests[path] = digest
		}
	}
}

var errWorkerImage = errors.New("worker image is missing, unsafe or invalid")

func workerDirectoryID(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

func workerAttachmentRoot(path string) (workspace.Worktree, error) {
	info, err := os.Lstat(path)
	if err != nil || !filepath.IsAbs(path) || !info.IsDir() {
		return workspace.Worktree{}, errWorkerImage
	}
	return workspace.Worktree{Path: path, Identity: workerDirectoryID(info)}, nil
}

// allowed is derived independently from runner output or the verified project
// change set, never from the report. Digests permit an exact generated file
// to move to its final project path without trusting its new name.
func loadWorkerAttachments(ctx context.Context, tree workspace.Worktree, items []workerAttachment, allowed []string, generated ...map[string][32]byte) ([]store.WorkerImage, error) {
	if len(items) == 0 {
		return nil, nil
	}
	pinned, err := workerAttachmentRoot(tree.Path)
	if err != nil || pinned.Identity != tree.Identity || len(items) > store.MaxAttachments {
		return nil, errWorkerImage
	}
	root, err := os.OpenRoot(tree.Path)
	if err != nil {
		return nil, errWorkerImage
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return nil, errWorkerImage
	}
	if workerDirectoryID(info) != tree.Identity {
		return nil, errWorkerImage
	}
	st := info.Sys().(*syscall.Stat_t)
	var images []store.WorkerImage
	seen := map[uint64]bool{}
	remaining := store.MaxAttachmentBytes
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := item.RelativePath
		if len(path) > 4096 || strings.Count(path, "/") > 64 || !slices.Contains(allowed, path) || !filepath.IsLocal(path) || filepath.Clean(path) != path ||
			strings.Contains(path, "\\") || strings.IndexFunc(path, unicode.IsControl) >= 0 {
			return nil, errWorkerImage
		}
		ext := filepath.Ext(path)
		switch strings.ToLower(ext) {
		case ".png", ".jpg", ".jpeg", ".webp":
		default:
			return nil, errWorkerImage
		}
		data, inode, err := readWorkerImage(root, path, remaining, st)
		if err != nil || seen[inode] {
			return nil, errWorkerImage
		}
		seen[inode] = true
		remaining -= len(data)
		native := false
		if len(generated) != 0 {
			sum := sha256.Sum256(data)
			digest, exists := generated[0][path]
			if exists && digest != sum {
				return nil, errWorkerImage
			}
			native = exists
			if !native {
				matched := false
				for _, digest := range generated[0] {
					if sum == digest {
						matched = true
						break
					}
				}
				if !matched {
					return nil, errWorkerImage
				}
			}
		}
		name := strings.TrimSpace(item.DisplayName)
		if name != "" && filepath.Ext(name) == "" {
			name += ext
		}
		// A display label may be prose ("Lantern v1.2"). Only an exact
		// runner-provided path and digest can supply a replacement filename.
		if name == "" || native && (!strings.EqualFold(filepath.Ext(name), ext) || strings.ContainsAny(name, "/\\") ||
			strings.HasPrefix(name, ".") || len(name) > 240 || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0) {
			name = filepath.Base(path)
		} else if !strings.EqualFold(filepath.Ext(name), ext) {
			return nil, errWorkerImage
		}
		img, err := store.NewWorkerImage(name, data)
		if err != nil {
			return nil, errWorkerImage
		}
		images = append(images, img)
	}
	return images, nil
}

// Pin each directory separately, so a concurrent rename cannot redirect the
// next lookup. Reject links and special files before opening the final entry.
func readWorkerImage(root *os.Root, path string, limit int, base *syscall.Stat_t) ([]byte, uint64, error) {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if part == "" || strings.HasPrefix(part, ".") {
			return nil, 0, errWorkerImage
		}
		entry, err := root.Lstat(part)
		if err != nil || entry.Sys().(*syscall.Stat_t).Dev != base.Dev {
			return nil, 0, errWorkerImage
		}
		if i < len(parts)-1 {
			if !entry.IsDir() {
				return nil, 0, errWorkerImage
			}
			next, err := root.OpenRoot(part)
			if err != nil {
				return nil, 0, errWorkerImage
			}
			defer next.Close()
			opened, err := next.Stat(".")
			if err != nil || !os.SameFile(entry, opened) {
				return nil, 0, errWorkerImage
			}
			root = next
			continue
		}
		if !entry.Mode().IsRegular() || entry.Sys().(*syscall.Stat_t).Nlink != 1 || entry.Size() <= 0 || entry.Size() > int64(limit) {
			return nil, 0, errWorkerImage
		}
		f, err := root.OpenFile(part, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, 0, errWorkerImage
		}
		defer f.Close()
		file, err := f.Stat()
		if err != nil || !os.SameFile(entry, file) || file.Sys().(*syscall.Stat_t).Nlink != 1 {
			return nil, 0, errWorkerImage
		}
		data, err := io.ReadAll(io.LimitReader(f, entry.Size()+1))
		if err != nil || int64(len(data)) != entry.Size() {
			return nil, 0, errWorkerImage
		}
		final, err := f.Stat()
		if err != nil || !entry.ModTime().Equal(final.ModTime()) || final.Sys().(*syscall.Stat_t).Nlink != 1 {
			return nil, 0, errWorkerImage
		}
		return data, final.Sys().(*syscall.Stat_t).Ino, nil
	}
	return nil, 0, errWorkerImage
}
