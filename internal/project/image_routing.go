package project

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func validateImageReply(output leadTurn, message store.Message) error {
	if !validImageRequest(output.Image) || output.Plan != nil || output.Review != nil || output.Done ||
		len(output.Replies)+len(output.Questions)+len(output.Assumptions) != 0 ||
		message.Author.Kind != "operator" || message.Skill != "" || isAnswer(message) ||
		message.TargetMemberID != "" || message.ThreadOf != "" {
		return errors.New("an attachment-only image needs a direct project chat request and no plan or other response")
	}
	return nil
}

// The final checkout must contain at least one path from the checked change
// list with the exact bytes observed from the active worker's image tool.
func verifyProjectImages(ctx context.Context, tree workspace.Worktree, required bool, paths []string, attachments []workerAttachment, generated map[string][32]byte) ([]store.WorkerImage, error) {
	for _, path := range paths {
		if _, temporary := generated[path]; temporary {
			return nil, errors.New("move the generated image to its project location before running the final check")
		}
	}
	if required {
		if len(generated) == 0 {
			return nil, errors.New("Codex did not produce a verified image for this part")
		}
		matches := false
		for _, path := range paths {
			switch strings.ToLower(filepath.Ext(path)) {
			case ".png", ".jpg", ".jpeg", ".webp":
			default:
				continue
			}
			images, err := loadWorkerAttachments(ctx, tree, []workerAttachment{{RelativePath: path}}, []string{path}, generated)
			if err == nil && len(images) == 1 {
				matches = true
				break
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if !matches {
			return nil, errors.New("the checked project changes do not contain the generated image")
		}
		return loadWorkerAttachments(ctx, tree, attachments, paths, generated)
	}
	return loadWorkerAttachments(ctx, tree, attachments, paths)
}
