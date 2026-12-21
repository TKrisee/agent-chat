package project

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

// recheckRetained uses the existing plan and real check receipts. It never
// treats an arbitrary detached HEAD as a settled candidate.
func (e *Engine) recheckRetained(ctx context.Context, s *projectState, part partSpec, tree workspace.Worktree, head string) partResult {
	result := partResult{part: part, tree: tree, commit: head}
	fail := func(err error) partResult {
		result.err = fmt.Errorf("retained part %s cannot be rechecked: %w", part.ID, err)
		return result
	}
	if !s.RecheckRequested {
		return fail(errors.New("send /resume to recheck the retained candidate"))
	}
	if tree.Project != s.Repository || s.Advance != nil || s.Delivery != nil {
		return fail(workspace.ErrStale)
	}

	planMessages, err := e.cfg.Store.Messages(ctx, s.RequesterID, s.ChannelID, 0, 200)
	if err != nil {
		return fail(err)
	}
	planSeq := int64(0)
	for _, message := range planMessages {
		if message.Kind == "plan" && message.Author.Kind == "app" && message.Card != nil && message.Card.PlanCard != nil {
			if message.Card.PlanCard.Rev == s.Plan.Revision {
				planSeq = message.Seq
			} else {
				planSeq = 0
			}
		}
	}
	if planSeq == 0 {
		return fail(errors.New("current plan revision has no matching published plan record"))
	}
	snapshot, err := e.cfg.Store.Snapshot(ctx, s.RequesterID)
	if err != nil {
		return fail(err)
	}
	partID := store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID)
	thread := ""
	for _, channel := range snapshot.Channels {
		if channel.ProjectID == s.ProjectID && channel.PartID == partID {
			thread = channel.ID
			break
		}
	}
	for _, projected := range snapshot.Parts {
		if projected.ID == partID && projected.ProjectID == s.ProjectID &&
			projected.Milestone == s.Plan.Milestone.Number && projected.CheckCommand == part.Check.Command {
			result.attempt = projected.Try
			break
		}
	}
	if thread == "" || result.attempt < 1 {
		return fail(errors.New("part thread or executed attempt does not match the current plan"))
	}
	messages, err := e.cfg.Store.Messages(ctx, s.RequesterID, thread, 0, 200)
	if err != nil {
		return fail(err)
	}
	var receipt *store.PartCheckCard
	for i := len(messages) - 1; i >= 0; i-- {
		message := messages[i]
		if message.Seq <= planSeq {
			break
		}
		if message.Kind == "check" && message.Author.Kind == "app" && message.Author.ID == "app" &&
			message.ThreadOf == partID && message.Card != nil && message.Card.PartCheckCard != nil {
			receipt = message.Card.PartCheckCard
			break
		}
	}
	if receipt == nil || !strings.EqualFold(receipt.Stage, "part") || receipt.Passed ||
		receipt.ExitCode == nil || *receipt.ExitCode == 0 || receipt.TreeID != head || receipt.Command != part.Check.Command {
		return fail(errors.New("no matching prior failed check for that immutable candidate"))
	}
	tip, err := e.cfg.Workspaces.InternalTip(ctx, s.Repository)
	if err != nil {
		return fail(err)
	}
	accepted := len(s.Completed) == 0 && tip == s.Anchor
	for _, item := range s.Completed {
		if item.Integration.Commit == tip && item.Check.Passed && item.Check.TreeID == item.AttemptHead {
			accepted = true
			break
		}
	}
	if !accepted {
		return fail(errors.New("integration tip is not the recorded checked tip"))
	}
	if err := e.cfg.Workspaces.VerifyRetained(ctx, tree, head, tip); err != nil {
		return fail(err)
	}

	result.summary = "Retained candidate verified; request a fresh worker-observed check."
	return result
}
