package project

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
)

const operatorImagePrompt = "Generate the requested image for this chat only with Codex image_generation. The app supplies an empty disposable workspace, with no project or check. Leave each generated PNG unchanged in generated_images/ under its original basename. Include its exact worktree-relative path and a short display name in WorkerReport.attachments. Do not edit any other files, install anything, run commands, or use Git. Return done only when the image exists. Otherwise return blocked.\n\nImage request:\n"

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

// An attachment-only job neither creates a project nor enters the delivery
// pipeline. The selected worker owns a fresh directory, even in a project chat.
func (e *Engine) operatorImage(ctx context.Context, s *projectState, message store.Message, request imageRequest) error {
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
	fail := func(text string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
			ChannelID: message.ChannelID, ClientID: clientID, Text: text,
		}); err != nil {
			return err
		}
		return e.cfg.Store.MarkProjectInput(ctx, message.ID)
	}
	dir, err := os.MkdirTemp(e.cfg.ContextDir, "image-worker-")
	if err != nil {
		return fail("Could not create an image workspace. Check available disk space and try again.")
	}
	defer os.RemoveAll(dir)
	scope := turnScope{Image: true, AttachmentOnly: true}
	if s != nil {
		scope.ProjectID = s.ProjectID
	}
	channel, err := e.open(ctx, dir, "narrow", "low", "codex:", true, scope)
	if err != nil {
		return fail(operatorImageBlocker(err))
	}
	defer closeChannel(channel)
	provider, model, _ := actualChoice(channel, "codex:")
	actor := store.Author{Kind: "worker", ID: "worker:image", Name: "Image worker", Provider: provider, Model: model}
	generated := make(map[string][32]byte)
	ctx = context.WithValue(ctx, generatedImageKey{}, generated)
	var report workerReport
	err = e.askValid(ctx, channel, s, "WorkerReport", operatorImagePrompt+request.Prompt, &report, func() error {
		return validateReport(report)
	})
	switch {
	case errors.Is(err, errInputPending):
		return err
	case err != nil:
		return fail(operatorImageBlocker(err))
	case report.Status != "done" || len(generated) == 0:
		return fail("Codex returned no verified image. Check that image generation is available and ask again.")
	}
	// Only the images the runner confirmed are attached. A report that lists
	// none presents them all; the workspace is never scanned for others.
	if len(report.Attachments) == 0 {
		for _, path := range slices.Sorted(maps.Keys(generated)) {
			report.Attachments = append(report.Attachments, workerAttachment{RelativePath: path, DisplayName: filepath.Base(path)})
		}
	}
	images, err := loadGeneratedImages(dir, report.Attachments, generated)
	if err != nil {
		return fail("The generated files could not be verified as safe image attachments. Try asking for fewer or smaller images.")
	}
	_, err = e.cfg.Store.SendWorkerImages(ctx, store.WorkerImageInput{
		ChannelID: message.ChannelID, SourceID: message.ID, ClientID: clientID, Author: actor, Text: report.Summary, Images: images,
	})
	return err
}
