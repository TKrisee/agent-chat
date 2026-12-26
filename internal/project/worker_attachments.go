package project

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
)

type workerAttachment struct {
	RelativePath string `json:"relative_path"`
	DisplayName  string `json:"display_name"`
}

type generatedImageKey struct{}

// recordGeneratedImages collects the images the runner confirms a turn
// generated, by worktree-relative path and content digest.
func recordGeneratedImages(ctx context.Context, paths []string, digests map[string][32]byte) {
	capture, ok := ctx.Value(generatedImageKey{}).(map[string][32]byte)
	if !ok {
		return
	}
	for _, path := range paths {
		if digest, exists := digests[path]; exists {
			capture[path] = digest
		}
	}
}

var errWorkerImage = errors.New("worker image is missing, unsafe or invalid")

// filesArgument is how an agent attaches files with an app tool.
var filesArgument = map[string]any{
	"type": "array", "maxItems": store.MaxAttachments, "items": map[string]any{"type": "string"},
	"description": "Files to attach, by their paths in your folder or $TMPDIR. A picture shows in the chat; any other file can be opened there.",
}

// read adds the files an agent attaches to the ones its message has, all or
// none, within the attachment limits. Each must be a regular file in a folder
// the agent works in, and hidden ones stay out: they hold settings and
// passwords.
func (w workplace) read(paths []string, files ...store.WorkerAttachment) ([]store.WorkerAttachment, error) {
	if len(files)+len(paths) > store.MaxAttachments {
		return nil, fmt.Errorf("one message can have %d files, and this one has %d already", store.MaxAttachments, len(files))
	}
	remaining := store.MaxAttachmentBytes
	for _, file := range files {
		remaining -= file.Size()
	}
	for _, path := range paths {
		data, err := w.readFile(path, remaining)
		if err != nil {
			return nil, fmt.Errorf("%s can't be attached: %w", path, err)
		}
		file, err := store.NewWorkerAttachment(filepath.Base(path), data)
		if err != nil {
			return nil, fmt.Errorf("%s can't be attached: give it a plain name", path)
		}
		remaining -= len(data)
		files = append(files, file)
	}
	return files, nil
}

func (w workplace) readFile(path string, limit int) ([]byte, error) {
	path = filepath.Clean(strings.Replace(path, "$TMPDIR", w.temp, 1)) // no shell has expanded it
	for _, folder := range append(slices.Clone(w.folders), w.temp) {
		inside := path
		if filepath.IsAbs(path) {
			inside, _ = filepath.Rel(folder, path)
		}
		if folder == "" || !filepath.IsLocal(inside) || strings.HasPrefix(inside, ".") || strings.Contains(filepath.ToSlash(inside), "/.") {
			continue
		}
		root, err := os.OpenRoot(folder)
		if err != nil {
			continue
		}
		defer root.Close()
		switch info, err := root.Lstat(inside); {
		case err != nil:
			continue
		case !info.Mode().IsRegular():
			return nil, errors.New("it is not a file")
		case info.Size() > int64(limit):
			return nil, fmt.Errorf("the files of one message can have %d MB together", store.MaxAttachmentBytes/1_000_000)
		}
		return root.ReadFile(inside)
	}
	return nil, errors.New("there is no such file in your folder or $TMPDIR")
}

// attachedTo tells an agent which files came with a message and, for one of a
// project, where keepFiles has written them down for its agents.
func (e *Engine) attachedTo(projectID string, files []store.Attachment) string {
	text := ""
	for _, file := range files {
		name := file.Name
		if projectID != "" {
			name = e.keptFile(projectID, file)
		}
		text += " [attached: " + name + "]"
	}
	return text
}

func (e *Engine) keptFile(projectID string, file store.Attachment) string {
	dir, _ := e.contextDir(projectID)
	return filepath.Join(dir, "files", file.ID, file.Name)
}

func (e *Engine) keepFiles(ctx context.Context, projectID string, files []store.Attachment) {
	for _, file := range files {
		path := e.keptFile(projectID, file)
		if _, err := os.Stat(path); err == nil {
			continue
		}
		_, data, err := e.cfg.Store.AttachmentContent(ctx, file.ID)
		if err == nil {
			err = errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), writeStateFile(path, data))
		}
		if err != nil {
			slog.Warn("Agents can't open a file from the chat", "file", file.Name, "error", err)
		}
	}
}

// collectionTool lets the Lead give the customer a selection of the chat's
// files as one download. The files stay where they are.
func (e *Engine) collectionTool(projectID string) mcpproxy.Internal {
	return mcpproxy.Internal{
		Name: "send_collection", Description: "Send the customer a selection of the files that came with messages in this chat, such as the pictures and videos they approved. It is one message with one download, which they can pass on to others. Look for the files with read_chat and files true.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"text", "files"},
			"properties": map[string]any{
				"text": text("The message, in plain words: what is in it, and what you left out and why."),
				"files": map[string]any{"type": "array", "minItems": 1, "maxItems": 200, "description": "In the order in which others should look at them.", "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"path", "name"},
					"properties": map[string]any{
						"path": text("The file's path, as read_chat shows it after attached."),
						"name": text("What it shows, in a few words that someone who doesn't know this chat understands. The file gets this name."),
					},
				}},
			},
		},
		Handle: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Text  string
				Files []struct{ Path, Name string }
			}
			if err := json.Unmarshal(args, &in); err != nil || len(in.Files) == 0 {
				return "", errors.New("give the message in text, and files as a list with a path and a name each")
			}
			post := store.ChatPost{ProjectID: projectID, From: leadID(projectID), Text: in.Text}
			for _, file := range in.Files {
				post.Collection = append(post.Collection, store.Attachment{ID: filepath.Base(filepath.Dir(file.Path)),
					Name: attachmentName(workerAttachment{RelativePath: file.Path, DisplayName: file.Name})})
			}
			_, _, err := e.say(ctx, post)
			if errors.Is(err, store.ErrNotFound) {
				return "", errors.New("not every file came with a message in this chat; give the paths as read_chat shows them")
			}
			return "Posted.", err
		},
	}
}

// attachmentName uses the worker's display name when it keeps the file's
// extension, and the file's own name otherwise.
func attachmentName(item workerAttachment) string {
	name, ext := strings.TrimSpace(item.DisplayName), filepath.Ext(item.RelativePath)
	if name != "" && filepath.Ext(name) == "" {
		name += ext
	}
	if name == "" || !strings.EqualFold(filepath.Ext(name), ext) || strings.ContainsAny(name, "/\\") {
		return filepath.Base(item.RelativePath)
	}
	return name
}

// loadGeneratedImages reads the images a report lists, all or none. Each must
// be a file the runner confirmed, with the same content.
func loadGeneratedImages(dir string, items []workerAttachment, generated map[string][32]byte) ([]store.WorkerImage, error) {
	if len(items) > store.MaxAttachments {
		return nil, errWorkerImage
	}
	var images []store.WorkerImage
	remaining := store.MaxAttachmentBytes
	for _, item := range items {
		data, err := workplace{folders: []string{dir}}.readFile(item.RelativePath, remaining)
		if digest, confirmed := generated[item.RelativePath]; err != nil || !confirmed || digest != sha256.Sum256(data) {
			return nil, errWorkerImage
		}
		image, err := store.NewWorkerImage(attachmentName(item), data)
		if err != nil {
			return nil, errWorkerImage
		}
		remaining -= len(data)
		images = append(images, image)
	}
	return images, nil
}
