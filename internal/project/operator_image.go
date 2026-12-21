package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
)

const operatorImagePrompt = "Generate the requested image for this chat only with Codex image_generation. The app supplies an empty disposable workspace, with no project or check. Leave each generated PNG unchanged in generated_images/ under its original basename. Include its exact worktree-relative path and a short display name in WorkerReport.attachments. Do not edit any other files, install anything, run commands, or use Git. Return done only when the image exists. Otherwise return blocked.\n\nImage request:\n"

// Use only fixed messages. Provider errors can contain private filesystem paths.
func operatorImageBlocker(err error) string {
	var outcome *modelOutcomeError
	switch {
	case errors.Is(err, runner.ErrImageVersion):
		return runner.ErrImageVersion.Error() + ". Update Codex and ask again."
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
	if !validImageRequest(&request) || message.Author.Kind != "operator" || message.ID == "" ||
		(s == nil && message.ChannelID != store.ShopID) || (s != nil && message.ChannelID != s.ChannelID) {
		return store.ErrInvalid
	}
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	pending, err := e.cfg.Store.PendingImageRequest(ctx, message.Author.ID, message.ChannelID, message.ID)
	if err != nil || !pending {
		return err
	}
	ctx, clear := e.activity(ctx, "Image worker", "Generating your image", message.ChannelID)
	defer clear()
	clientID := "image:" + message.ID
	fail := func(text string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := e.cfg.Store.SendAppMessage(ctx, message.Author.ID, store.AppMessageInput{
			ChannelID: message.ChannelID, RequesterID: message.Author.ID, ClientID: clientID, Text: text,
		}); err != nil {
			return err
		}
		return e.cfg.Store.MarkProjectInput(ctx, message.ID)
	}
	dir, err := os.MkdirTemp(e.cfg.ContextDir, "image-worker-")
	if err != nil {
		return fail("Could not create an image workspace. Check available disk space and try again.")
	}
	tree, err := workerAttachmentRoot(dir)
	if err != nil {
		return fail("Could not verify the image workspace. Please try again.")
	}
	scratch, err := os.OpenRoot(dir)
	if err != nil {
		return fail("Could not verify the image workspace. Please try again.")
	}
	defer scratch.Close()
	owned, err := scratch.Stat(".")
	if err != nil || workerDirectoryID(owned) != tree.Identity {
		return fail("Could not verify the image workspace. Please try again.")
	}
	settled, retainVerified := true, false
	defer func() {
		// Keep the original descriptor pinned through cleanup. A replaced
		// directory or unconfirmed provider stop must be left alone.
		if !settled || retainVerified {
			return
		}
		if current, err := os.Lstat(dir); err == nil && os.SameFile(owned, current) {
			// Remove only the runner's output folder through the pinned root.
			// Leave unrelated entries intact if the worker violated its scope.
			_ = scratch.RemoveAll("generated_images")
			_ = os.Remove(dir)
		}
	}()
	scope := turnScope{Image: true, AttachmentOnly: true, OfflineOnly: true}
	if s != nil {
		scope.ProjectID = s.ProjectID
	}
	channel, err := e.open(ctx, tree.Path, "narrow", "low", "codex:", true, scope)
	if err != nil {
		return fail(operatorImageBlocker(err))
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if channel.Close(closeCtx) != nil {
			settled = false
		}
	}()
	provider, model := actualChoice(channel, "codex:")
	actor := store.Author{Kind: "worker", ID: "worker:image", Name: "Image worker", Provider: provider, Model: model}
	ctx = context.WithValue(ctx, receiptKey{}, inputReceipt{message: message, recipient: actor.ID, handoff: true})
	var paths []string
	generated := make(map[string][32]byte)
	ctx = withGeneratedImages(ctx, &paths, generated)
	var report workerReport
	err = e.askValid(ctx, channel, s, "WorkerReport", operatorImagePrompt+request.Prompt, &report, func() error {
		return validateReport(report)
	})
	if err != nil {
		var outcome *modelOutcomeError
		if errors.As(err, &outcome) && uncertainOutcome(outcome.Outcome) {
			settled = false
			return fail("The image worker disconnected before confirming completion. No image was attached.")
		}
		if ctx.Err() == nil || len(paths) == 0 {
			return fail(operatorImageBlocker(err))
		}
		// A cancellation can race a completed native transfer. Verify only
		// runner-confirmed outputs before deciding what must be kept.
		report.Attachments = nil
	} else if report.Status != "done" || report.Prepare != nil || len(paths) == 0 {
		return fail("Codex returned no verified image. Check that image generation is available and ask again.")
	}
	// A provider-confirmed output can still be presented if the report omitted
	// attachments. Never scan the workspace for plausible substitutes.
	if len(report.Attachments) == 0 {
		for _, path := range paths {
			report.Attachments = append(report.Attachments, workerAttachment{RelativePath: path, DisplayName: filepath.Base(path)})
		}
	}
	images, err := loadWorkerAttachments(context.WithoutCancel(ctx), tree, report.Attachments, paths, generated)
	if err != nil {
		return fail("The generated files could not be verified as safe image attachments. Try asking for fewer or smaller images.")
	}
	if err := ctx.Err(); err != nil {
		retainVerified = true
		return err
	}
	_, err = e.cfg.Store.SendWorkerImages(ctx, message.Author.ID, store.WorkerImageInput{
		ChannelID: message.ChannelID, SourceID: message.ID, ClientID: clientID, Author: actor, Text: report.Summary, Images: images,
	})
	retainVerified = err != nil
	return err
}
