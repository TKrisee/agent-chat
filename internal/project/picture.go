package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
)

// pictureLimit is how long a picture may take.
const pictureLimit = 9 * time.Minute

// canDraw reports whether the project may use a Codex model: only Codex makes
// pictures.
func (e *Engine) canDraw(ctx context.Context, projectID string) bool {
	policy, err := e.costFor(ctx, projectID)
	return err == nil && policy != nil && slices.ContainsFunc(policy.Models, func(model string) bool {
		return strings.HasPrefix(model, "codex:") && len(policy.Supported(model)) != 0
	})
}

// pictureTool has an image worker make a picture for an agent and saves it in
// that agent's folder.
func (e *Engine) pictureTool(projectID string) mcpproxy.Internal {
	return mcpproxy.Internal{
		Name: "make_picture", Timeout: pictureLimit + time.Minute,
		Description: "One of the ways to get a picture: a Codex worker makes it, or changes one, from your words and reference pictures, and it is saved in your folder. It can generate pictures and draw them with code, and takes what suits yours unless you name a way. This takes a few minutes. Drawing it yourself with code is just as good where that fits better. The house skill make-pictures says what each way is good for.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{},
			"properties": map[string]any{
				"prompt":  text("Everything the picture should show and how it should look. Whoever makes it sees only this and the references. Leave it out to wait for a picture that is still being made."),
				"save_as": text("Where to save it: a new path in your folder that ends with .png."),
				"references": map[string]any{
					"type": "array", "maxItems": 5, "description": "Pictures to go by, such as an approved design.",
					"items": map[string]any{
						"type": "object", "additionalProperties": false, "required": []string{"path", "use"},
						"properties": map[string]any{
							"path": text("The picture's path in a folder you can read, or as the chat shows it after attached."),
							"use":  text("What to take from it: the style only, this person, the layout. Or: change this picture."),
						},
					},
				},
			},
		},
		Handle: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Prompt     string
				SaveAs     string `json:"save_as"`
				References []struct{ Path, Use string }
			}
			if json.Unmarshal(args, &in) != nil {
				return "", errors.New("give prompt and save_as as texts, and references as a list with a path and a use each")
			}
			var start func(context.Context) (string, error)
			if strings.TrimSpace(in.Prompt) != "" {
				place, left := workplaceOf(ctx), store.MaxAttachmentBytes
				save, err := newPicture(place.folders[0], in.SaveAs)
				if err != nil {
					return "", err
				}
				var references []pictureReference
				for _, reference := range in.References {
					data, err := place.readFile(reference.Path, left)
					if err != nil {
						return "", fmt.Errorf("%s: %w", reference.Path, err)
					}
					if _, kind := store.AttachmentType(reference.Path, data); kind != "image" {
						return "", fmt.Errorf("%s isn't a picture", reference.Path)
					}
					left -= len(data)
					references = append(references, pictureReference{reference.Path, reference.Use, data})
				}
				start = func(ctx context.Context) (string, error) {
					defer step(ctx, " is having a picture made")()
					// The picture's turn isn't the one of the agent that asked for it.
					for _, key := range []any{seatKey{}, activityKey{}} {
						ctx = context.WithValue(ctx, key, nil)
					}
					ctx, cancel := context.WithTimeoutCause(ctx, pictureLimit, errors.New("the picture took too long; ask for a simpler one"))
					defer cancel()
					made, err := e.draw(ctx, projectID, in.Prompt, references)
					if err != nil {
						return "", cmp.Or(context.Cause(ctx), err)
					}
					data, err := made.images[len(made.images)-1].PNG()
					if err != nil {
						return "", err
					}
					if err := save(data); err != nil {
						return "", err
					}
					return "Saved as " + filepath.Join(place.folders[0], filepath.Clean(in.SaveAs)) + ". Open it and look at it before you use it or show it to anyone.", nil
				}
			}
			at, _ := ctx.Value(seatKey{}).(*seat)
			switch {
			case at != nil && at.commands != nil:
				return at.commands.Run(ctx, "make_picture", start == nil, messageCame+"Then call make_picture without a prompt for the picture.", start)
			case start == nil:
				return "", errors.New("say in prompt what the picture shows")
			}
			return start(ctx)
		},
	}
}

// newPicture checks where an agent wants its picture and returns what saves it
// there. The folder is opened as a root, so no link leads out of it.
func newPicture(folder, path string) (func([]byte) error, error) {
	path = filepath.Clean(path)
	if !filepath.IsLocal(path) || hidden(path) || !strings.EqualFold(filepath.Ext(path), ".png") {
		return nil, errors.New("save_as must be a path in your folder that ends with .png")
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if _, err := root.Lstat(path); err == nil {
		return nil, errors.New("save_as names a file that is there already; give the picture a new name")
	}
	return func(data []byte) error {
		root, err := os.OpenRoot(folder)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := root.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		file, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(0o644))
		if err != nil {
			return err
		}
		_, err = file.Write(data)
		return errors.Join(err, file.Close())
	}, nil
}

// hidden reports whether a clean relative path has a hidden file or folder in
// it: they hold settings and passwords.
func hidden(path string) bool {
	return strings.HasPrefix(path, ".") && path != "." || strings.Contains(filepath.ToSlash(path), "/.")
}
