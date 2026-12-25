package runner

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/platform"
)

const maxGeneratedImage = 32 << 20
const maxImageFrame = (maxGeneratedImage+2)/3*4 + maxFrame
const generatedImageDirectory = "generated_images"

var imageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
var (
	ErrImageStaging  = errors.New("Codex image staging is unavailable for this worker")
	ErrImageArtifact = errors.New("The worker could not import the Codex image. A staged copy may remain in the Codex image folder.")
)

type imageItem struct{ status, savedPath string }

// imageScope is the folder Codex saves generated images in, as configured
// and as its real path, for one worker thread.
type imageScope struct{ roots []string }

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

func prepareImageScope(home, cwd string) *imageScope {
	real, err := filepath.EvalSymlinks(home)
	if home == "" || err != nil || platform.Inside(real, cwd) || platform.Inside(cwd, real) {
		return nil
	}
	return &imageScope{roots: []string{filepath.Join(home, generatedImageDirectory), filepath.Join(real, generatedImageDirectory)}}
}

// transfer moves the image Codex saved for item id into the worktree's
// generated_images folder. The file must be a PNG in this thread's Codex
// image folder, and an existing file in the worktree is never replaced.
func (scope *imageScope) transfer(cwd, thread, id string, item imageItem) (string, [32]byte, error) {
	var digest [32]byte
	name := id + ".png"
	saved := filepath.Dir(item.savedPath)
	if !imageID.MatchString(id) || !imageID.MatchString(thread) || item.status != "completed" ||
		filepath.Base(item.savedPath) != name || filepath.Base(saved) != thread || !slices.Contains(scope.roots, filepath.Dir(saved)) {
		return "", digest, ErrImageArtifact
	}
	info, err := os.Lstat(item.savedPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > maxGeneratedImage {
		return "", digest, ErrImageArtifact
	}
	data, err := os.ReadFile(item.savedPath)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > 8192 || config.Height > 8192 {
		return "", digest, ErrImageArtifact
	}
	// The worktree is opened as a root, so a link the agent planted there
	// can't send the file elsewhere.
	worktree, err := os.OpenRoot(cwd)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	defer worktree.Close()
	relative := filepath.Join(generatedImageDirectory, name)
	if err := worktree.MkdirAll(generatedImageDirectory, 0700); err != nil {
		return "", digest, ErrImageArtifact
	}
	output, err := worktree.OpenFile(relative, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", digest, ErrImageArtifact
	}
	_, writeErr := output.Write(data)
	if err := errors.Join(writeErr, output.Close()); err != nil {
		_ = worktree.Remove(relative)
		return "", digest, ErrImageArtifact
	}
	_ = os.Remove(item.savedPath)
	return relative, sha256.Sum256(data), nil
}

func (t *codexTurn) observeImage(f frame) {
	if t.session.images == nil || f.method != "item/completed" || f.image.status != "completed" {
		return
	}
	path, digest, err := t.session.images.transfer(t.session.opt.CWD, t.session.id, f.item, f.image)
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

const imageWorkspaceInstructions = "For generated PNGs, Slop Machine moves the native output immediately into the worktree at generated_images/ with the same basename. Use the worktree-relative file, not the original path in the image tool response."

func withImageWorkspaceInstructions(text string) string {
	return strings.TrimSpace(text + "\n\n" + imageWorkspaceInstructions)
}
