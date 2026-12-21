package runner

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

const maxGeneratedImage = 32 << 20
const maxImageFrame = (maxGeneratedImage+2)/3*4 + maxFrame
const generatedImageDirectory = "generated_images"

var imageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
var (
	ErrImageVersion  = errors.New("Codex image generation requires Codex CLI " + MinimumCodexVersion + " or later")
	ErrImageStaging  = errors.New("Codex image staging is unavailable for this worker")
	ErrImageArtifact = errors.New("The worker could not import the Codex image. A staged copy may remain in the Codex image folder.")
)

type imageItem struct {
	status, savedPath string
	digest            [32]byte
	inline, fileRef   bool
}

type imageScope struct {
	homePath, sourcePath            string
	homeReal, thread                string
	homeIdentity, workspaceIdentity os.FileInfo
	sourceIdentity                  os.FileInfo
}

func effectiveCodexHome() string {
	if path := os.Getenv("CODEX_HOME"); filepath.IsAbs(path) {
		return filepath.Clean(path)
	} else if path != "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".codex")
}

func prepareImageScope(home, cwd string) (*imageScope, error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" || home == "" {
		return nil, ErrImageArtifact
	}
	real, err := filepath.EvalSymlinks(home)
	if err != nil || pathContains(real, cwd) || pathContains(cwd, real) {
		return nil, ErrImageArtifact
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return nil, ErrImageArtifact
	}
	defer root.Close()
	homeIdentity, err := root.Stat(".")
	if err != nil {
		return nil, ErrImageArtifact
	}
	workspace, err := os.Lstat(cwd)
	if err != nil || !workspace.IsDir() {
		return nil, ErrImageArtifact
	}
	scope := &imageScope{homePath: filepath.Join(home, generatedImageDirectory),
		sourcePath: filepath.Join(real, generatedImageDirectory), homeReal: real,
		homeIdentity: homeIdentity, workspaceIdentity: workspace}
	if err := scope.checkStagingRoot(""); err != nil {
		return nil, err
	}
	return scope, nil
}

func (scope *imageScope) checkStagingRoot(thread string) error {
	home, err := os.OpenRoot(scope.homeReal)
	if err != nil {
		return ErrImageArtifact
	}
	defer home.Close()
	identity, err := home.Stat(".")
	if err != nil || !os.SameFile(identity, scope.homeIdentity) {
		return ErrImageArtifact
	}
	// The provider creates its output directory only when it produces an image.
	if _, err := home.Lstat(generatedImageDirectory); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return ErrImageArtifact
	}
	generated, err := openImageDirectory(home, generatedImageDirectory)
	if err != nil {
		return ErrImageArtifact
	}
	defer generated.Close()
	if thread != "" {
		if _, err := generated.Lstat(thread); !errors.Is(err, os.ErrNotExist) {
			return ErrImageArtifact
		}
	}
	return nil
}

func (scope *imageScope) bindThread(thread string) error {
	if !imageID.MatchString(thread) {
		return ErrImageArtifact
	}
	if err := scope.checkStagingRoot(thread); err != nil {
		return err
	}
	scope.thread = thread
	scope.homePath = filepath.Join(scope.homePath, thread)
	scope.sourcePath = filepath.Join(scope.sourcePath, thread)
	return nil
}

func openImageDirectory(root *os.Root, name string) (*os.Root, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() {
		return nil, ErrImageArtifact
	}
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, ErrImageArtifact
	}
	opened, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		dir.Close()
		return nil, ErrImageArtifact
	}
	return dir, nil
}

func (scope *imageScope) transfer(cwd, id string, item imageItem) (relative string, digest [32]byte, err error) {
	if !imageID.MatchString(id) || item.status != "completed" || !(item.inline || item.fileRef) {
		return "", digest, ErrImageArtifact
	}
	name := id + ".png"
	if item.savedPath != filepath.Join(scope.homePath, name) && item.savedPath != filepath.Join(scope.sourcePath, name) {
		return "", digest, ErrImageArtifact
	}
	home, err := os.OpenRoot(scope.homeReal)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	defer home.Close()
	identity, err := home.Stat(".")
	if err != nil || !os.SameFile(identity, scope.homeIdentity) {
		return "", digest, ErrImageArtifact
	}
	generated, err := openImageDirectory(home, generatedImageDirectory)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	defer generated.Close()
	source, err := openImageDirectory(generated, scope.thread)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	defer source.Close()
	identity, err = source.Stat(".")
	if err != nil || scope.sourceIdentity != nil && !os.SameFile(identity, scope.sourceIdentity) {
		return "", digest, ErrImageArtifact
	}
	scope.sourceIdentity = identity
	entry, err := source.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() {
		return "", digest, ErrImageArtifact
	}
	handle, err := source.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	defer handle.Close()
	info, err := handle.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(entry, info) || info.Size() < 1 || info.Size() > maxGeneratedImage {
		return "", digest, ErrImageArtifact
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) {
		return "", digest, ErrImageArtifact
	}
	data, err := io.ReadAll(io.LimitReader(handle, maxGeneratedImage+1))
	if err != nil || int64(len(data)) != info.Size() {
		return "", digest, ErrImageArtifact
	}
	digest = sha256.Sum256(data)
	if item.inline && digest != item.digest {
		return "", digest, ErrImageArtifact
	}

	// Only after positive provenance may we unlink a source. Unlink the exact
	// name from the anchored thread directory, never a path from the wire.
	removeSource := func() bool {
		current, err := source.Lstat(name)
		return err == nil && current.Mode().IsRegular() && os.SameFile(current, info) && source.Remove(name) == nil
	}
	placed := false
	defer func() {
		if !placed {
			_ = removeSource()
		}
	}()

	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > 8192 || config.Height > 8192 {
		return "", digest, ErrImageArtifact
	}
	destination, err := os.OpenRoot(cwd)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	defer destination.Close()
	identity, err = destination.Stat(".")
	if err != nil || !os.SameFile(identity, scope.workspaceIdentity) {
		return "", digest, ErrImageArtifact
	}
	if err := destination.Mkdir(generatedImageDirectory, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", digest, ErrImageArtifact
	}
	dir, err := openImageDirectory(destination, generatedImageDirectory)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	defer dir.Close()
	output, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	outputIdentity, statErr := output.Stat()
	_, writeErr := output.Write(data)
	closeErr := output.Close()
	if statErr != nil || writeErr != nil || closeErr != nil || !removeSource() {
		if current, err := dir.Lstat(name); err == nil && outputIdentity != nil && os.SameFile(current, outputIdentity) {
			_ = dir.Remove(name)
		}
		return "", digest, ErrImageArtifact
	}
	placed = true
	return filepath.Join(generatedImageDirectory, name), digest, nil
}

func (t *Turn) observeImage(f frame) {
	if t.session.images == nil {
		return
	}
	if !imageID.MatchString(f.item) {
		if f.method == "item/completed" && f.image.status == "completed" {
			t.imageTransferFailed = true
		}
		return
	}
	switch f.method {
	case "item/started":
		if f.image.status == "in_progress" && !t.imageSeen[f.item] && len(t.imageStarts)+len(t.imageSeen) < 16 {
			if t.imageStarts == nil {
				t.imageStarts = make(map[string]bool)
			}
			t.imageStarts[f.item] = true
		}
	case "item/completed":
		if t.imageSeen[f.item] || f.image.status != "completed" {
			delete(t.imageStarts, f.item)
			return
		}
		if !t.imageStarts[f.item] {
			t.imageTransferFailed = true
			return
		}
		delete(t.imageStarts, f.item)
		if t.imageSeen == nil {
			t.imageSeen = make(map[string]bool)
		}
		t.imageSeen[f.item] = true
		path, digest, err := t.session.images.transfer(t.session.opt.CWD, f.item, f.image)
		if err != nil {
			t.imageTransferFailed = true
			return
		}
		if t.imageDigests == nil {
			t.imageDigests = make(map[string][32]byte)
		}
		path = filepath.ToSlash(path)
		t.imageDigests[path] = digest
		t.generatedImages = append(t.generatedImages, path)
	}
}

const imageWorkspaceInstructions = "For generated PNGs, Agent Chat moves the native output immediately into the worktree at generated_images/ with the same basename. Use the worktree-relative file, not the original path in the image tool response."

func withImageWorkspaceInstructions(text string) string {
	return strings.TrimSpace(text + "\n\n" + imageWorkspaceInstructions)
}
