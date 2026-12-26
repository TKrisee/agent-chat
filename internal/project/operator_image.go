package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

// Use only fixed messages. Provider errors can contain private filesystem paths.
func operatorImageBlocker(err error) string {
	var outcome *modelOutcomeError
	switch {
	case errors.Is(err, runner.ErrImageStaging):
		return "Codex could not prepare a safe image output folder. Check the generated_images directory in your Codex home for links or permission issues, then ask again."
	case errors.Is(err, runner.ErrImageArtifact) || (errors.As(err, &outcome) && outcome.Outcome == runner.OutcomeFailed && outcome.Detail == runner.ErrImageArtifact.Error()):
		return runner.ErrImageArtifact.Error() + " Check that Codex saves PNGs in its standard generated_images folder and that the folder is writable."
	default:
		return "Image generation needs a supported Codex installation and an available Codex model. Check your sign-in, model settings and usage allowance, then ask again."
	}
}

// pictureReference is a picture for the image worker to go by.
type pictureReference struct {
	name, use string
	data      []byte
}

type drawing struct {
	images []store.WorkerImage
	report workerReport
	author store.Author
}

// draw has a Codex worker make pictures, generated or drawn with code, in a
// folder of its own, which goes afterwards. An error's text is for the customer or the agent that asked.
func (e *Engine) draw(ctx context.Context, projectID, prompt string, references []pictureReference) (drawing, error) {
	var made drawing
	dir, err := os.MkdirTemp(e.cfg.ContextDir, "image-worker-")
	if err != nil {
		return made, errors.New("Could not create an image workspace. Check available disk space and try again.")
	}
	defer os.RemoveAll(dir)
	ask := "Make this picture:\n" + prompt
	if len(references) != 0 {
		ask += "\n\nReference pictures in your folder, and what each is for:"
	}
	for i, reference := range references {
		name := fmt.Sprintf("reference-%d%s", i+1, strings.ToLower(filepath.Ext(reference.name)))
		if err := os.WriteFile(filepath.Join(dir, name), reference.data, 0o600); err != nil {
			return made, errors.New("Could not save the reference pictures. Check available disk space and try again.")
		}
		ask += "\n- " + name + ": " + reference.use
	}
	channel, err := e.open(ctx, dir, "narrow", "low", "codex:", true, turnScope{ProjectID: projectID, Image: true, AttachmentOnly: true})
	if err != nil {
		return made, errors.New(operatorImageBlocker(err))
	}
	defer closeChannel(channel)
	provider, model, _ := actualChoice(channel, "codex:")
	made.author = store.Author{Kind: "worker", ID: "worker:image", Name: "Image worker", Provider: provider, Model: model}
	var generated []string
	err = e.askValid(context.WithValue(ctx, generatedImageKey{}, &generated), channel, nil, "WorkerReport", ask, &made.report, func() error {
		if made.images, _ = loadPictures(dir, made.report.Attachments); made.images != nil || len(generated) != 0 {
			return nil
		}
		if made.report.Status == "done" {
			return fmt.Errorf("%w: attachments must list the finished pictures, PNG, JPEG or WebP files in this folder", errInvalidResult)
		}
		return validateReport(made.report)
	})
	if made.images == nil {
		// What was generated is there, also when the report doesn't list it or never came.
		var items []workerAttachment
		for _, path := range generated {
			items = append(items, workerAttachment{RelativePath: path})
		}
		if made.images, _ = loadPictures(dir, items); made.images != nil {
			made.report.Summary = "" // it speaks of no picture
		}
	}
	switch {
	case ctx.Err() != nil:
		return made, ctx.Err()
	case made.images != nil:
	case made.report.Blocker != nil:
		return made, errors.New("There is no picture: " + made.report.Blocker.Detail)
	case errors.Is(err, errInvalidResult):
		return made, errors.New("The image worker handed in no usable picture. Try asking for fewer or smaller ones.")
	default:
		return made, errors.New(operatorImageBlocker(err))
	}
	return made, nil
}

// operatorImage makes the picture a customer asks for in the Shop. It neither
// creates a project nor enters the delivery pipeline.
func (e *Engine) operatorImage(ctx context.Context, message store.Message, request imageRequest) error {
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-pausing(ctx):
		return errInputPending
	case <-ctx.Done():
		return ctx.Err()
	}
	ctx, clear := e.activity(ctx, "Image worker", "Generating your image", message.ChannelID)
	defer clear()
	clientID := "image:" + message.ID
	var references []pictureReference
	for _, file := range message.Attachments {
		if file.Kind != "image" {
			continue
		}
		_, data, err := e.cfg.Store.AttachmentContent(ctx, file.ID)
		if err != nil {
			return err
		}
		references = append(references, pictureReference{file.Name, "the customer sent it with the request", data})
	}
	made, err := e.draw(ctx, "", request.Prompt, references)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
			ChannelID: message.ChannelID, ClientID: clientID, Text: err.Error(),
		}); err != nil {
			return err
		}
		return e.cfg.Store.MarkProjectInput(ctx, message.ID)
	}
	_, err = e.cfg.Store.SendWorkerImages(ctx, store.WorkerImageInput{
		ChannelID: message.ChannelID, SourceID: message.ID, ClientID: clientID, Author: made.author, Text: made.report.Summary, Images: made.images,
	})
	return err
}
