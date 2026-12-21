package project

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

const multiTargetRetryInterval = 15 * time.Second

type multiTargetHold struct{ cause error }

func (h *multiTargetHold) Error() string { return h.cause.Error() }
func (h *multiTargetHold) Unwrap() error { return h.cause }

func targetRetry(err error) error {
	if errors.Is(err, workspace.ErrPending) || errors.Is(err, workspace.ErrStale) {
		return &multiTargetHold{cause: err}
	}
	return err
}

type multiDeliveryMember struct {
	ID, Target, Checked string
	Candidate           *workspace.Delivery
	Published           bool
}

type multiDeliveryIntent struct {
	ResumeBefore        int64 `json:",omitempty"`
	Revision, Milestone int
	Members             []multiDeliveryMember
	Check               checks.Result
	CheckVector         string
	Review              leadTurn
}

func (intent *multiDeliveryIntent) deferInput(message store.Message) bool {
	return intent != nil && ordinaryDeliveryInput(message) && message.Seq > 0 && message.Seq < intent.ResumeBefore
}

func ordinaryDeliveryInput(message store.Message) bool {
	return messageControl(message) == "" && !isAnswer(message) && !isNonWorkInput(message)
}

func (intent *multiDeliveryIntent) vector() string {
	hash := sha256.New()
	for _, member := range intent.Members {
		fmt.Fprintf(hash, "%s\x00%s\x00%s\x00", member.ID, member.Target, member.Checked)
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func (e *Engine) prepareMultiDelivery(ctx context.Context, s *projectState) (*multiDeliveryIntent, error) {
	intent := &multiDeliveryIntent{Revision: s.Plan.Revision, Milestone: s.Plan.Milestone.Number}
	for i := range s.Members {
		member := &s.Members[i]
		target, err := e.cfg.Workspaces.DeliveryTarget(ctx, member.Repository)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", member.Name, err)
		}
		intent.Members = append(intent.Members, multiDeliveryMember{ID: member.ID, Target: target, Checked: target})
	}
	return intent, nil
}

func (e *Engine) replaceMultiCandidate(ctx context.Context, s *projectState, intent *multiDeliveryIntent, i int, tip string) error {
	item, member := &intent.Members[i], &s.Members[i]
	pending := len(s.Cleanup)
	candidate, err := e.cfg.Workspaces.PrepareDeliveryRecorded(ctx, member.Repository, member.Anchor, tip, s.Plan.Milestone.Title, func(tree workspace.Worktree) error {
		s.Cleanup = append(s.Cleanup, tree)
		return e.save(ctx, s, "")
	})
	if err != nil {
		return fmt.Errorf("%s: %w", member.Name, err)
	}
	s.Cleanup = s.Cleanup[:pending]
	if item.Candidate != nil {
		s.Cleanup = append(s.Cleanup, settled(item.Candidate.Worktree, item.Candidate.Candidate))
	}
	item.Target, item.Checked, item.Candidate = candidate.Parent, candidate.Candidate, &candidate
	return e.save(ctx, s, "")
}

func (e *Engine) reviewMultiDelivery(ctx context.Context, s *projectState, packet string) error {
	intent, err := e.prepareMultiDelivery(ctx, s)
	if err != nil {
		return err
	}
	// The draft remains durable while the exact composite is checked/reviewed.
	s.MultiDelivery = intent
	if err := e.save(ctx, s, ""); err != nil {
		return err
	}
	return e.publishMultiDelivery(ctx, s, packet)
}

func (e *Engine) acceptMultiDelivery(ctx context.Context, s *projectState, intent *multiDeliveryIntent, packet string) error {
	if packet == "" {
		tip, err := e.cfg.Workspaces.InternalTip(ctx, s.Repository)
		if err != nil {
			return err
		}
		packet, err = e.contextPacket(ctx, s, tip)
		if err != nil {
			return err
		}
	}
	args := []string{}
	details := []string{}
	for i, item := range intent.Members {
		details = append(details, fmt.Sprintf("%s checked at %s", s.Members[i].Name, item.Checked))
		if item.Candidate != nil {
			args = append(args, item.Candidate.Worktree.Path)
			details = append(details, "candidate folder: "+item.Candidate.Worktree.Path)
		}
	}
	channel, err := e.lead(ctx, s, filepath.Dir(packet), args...)
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf("Review milestone %d, revision %d against this exact composite: %s. Context: %s. Verified check %q passed: %s. Accept with the next milestone only (or done when final), or rework this milestone. For launch, name one changed member whose local artifact was verified, or return null.", intent.Milestone, intent.Revision, strings.Join(details, "; "), packet, intent.Check.Command, learningTail(intent.Check.Stdout))
	var output leadTurn
	if err := e.askLead(ctx, channel, s, "Reviewing multi-folder milestone", prompt, &output, func() error {
		if err := validateReview(s, output); err != nil {
			return err
		}
		return e.validateMultiLaunch(ctx, s, intent, output.Review)
	}); err != nil {
		return err
	}
	key := fmt.Sprintf("multi-review:%d:%s", intent.Revision, intent.CheckVector)
	if err := e.saveQuestions(ctx, s, output.Questions, key); err != nil {
		return err
	}
	if err := e.replies(ctx, s, output, key, store.Message{}); err != nil {
		return err
	}
	if output.Review.Verdict == "rework" {
		if err := e.stageRevision(ctx, s, *output.Plan); err != nil {
			return err
		}
		for _, item := range intent.Members {
			if item.Candidate != nil {
				s.Cleanup = append(s.Cleanup, settled(item.Candidate.Worktree, item.Candidate.Candidate))
			}
		}
		s.MultiDelivery = nil
		applyRevision(s, *output.Plan)
		s.Parked = hasOpenQuestion(s)
		return errors.Join(e.save(ctx, s, ""), e.projectPlan(ctx, s))
	}
	intent.Review = output
	return e.save(ctx, s, "")
}

func (e *Engine) syncMultiInputs(ctx context.Context, s *projectState, intent *multiDeliveryIntent) error {
	for i := range intent.Members {
		item, member := &intent.Members[i], &s.Members[i]
		if item.ID != member.ID {
			return workspace.ErrStale
		}
		if item.Candidate != nil {
			recovered, err := e.cfg.Workspaces.Recover(ctx, member.Repository, *item.Candidate)
			if err != nil {
				return err
			}
			if item.Published && recovered.Status != workspace.Published {
				return fmt.Errorf("%s: previously published commit is no longer on the target branch", member.Name)
			}
			if !item.Published && recovered.Status == workspace.Published {
				item.Published = true
				if err := e.save(ctx, s, ""); err != nil {
					return err
				}
			}
		}
		target, err := e.cfg.Workspaces.DeliveryTarget(ctx, member.Repository)
		if err != nil {
			return targetRetry(fmt.Errorf("%s: %w", member.Name, err))
		}
		if item.Candidate == nil {
			tip, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
			if err != nil {
				return err
			}
			if tip != member.Anchor {
				if err := e.replaceMultiCandidate(ctx, s, intent, i, tip); err != nil {
					return err
				}
				continue
			}
		}
		if item.Candidate == nil || item.Published {
			// A just-published candidate already participated in the proof.
			// Recheck only if this now-external input moves beyond that commit.
			if item.Checked != target {
				item.Checked, item.Target = target, target
			}
			continue
		}
		tip, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
		if err != nil {
			return err
		}
		if tip != item.Candidate.Tip {
			return fmt.Errorf("%s: integration tip changed", member.Name)
		}
		if target != item.Candidate.Parent {
			if err := e.replaceMultiCandidate(ctx, s, intent, i, tip); err != nil {
				return err
			}
		}
	}
	return e.save(ctx, s, "")
}

func (e *Engine) publishMultiDelivery(ctx context.Context, s *projectState, packet string) error {
	intent := s.MultiDelivery
	if intent == nil || intent.Revision != s.Plan.Revision || intent.Milestone != s.Plan.Milestone.Number || len(intent.Members) != len(s.Members) {
		return workspace.ErrStale
	}
	if s.Control != "" || s.Quarantine != "" || hasOpenQuestion(s) {
		return errors.New("multi-folder delivery is held")
	}
	queued, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return err
	}
	for _, input := range queued {
		if input.ChannelID == s.ChannelID && !isNonWorkInput(input) && !intent.deferInput(input) {
			return errInputPending
		}
	}
	if err := e.syncMultiInputs(ctx, s, intent); err != nil {
		return e.holdMultiDelivery(ctx, s, intent, err)
	}
	settings, err := e.cfg.Store.ProjectWorkspace(ctx, s.RequesterID, s.ProjectID)
	if err != nil {
		return err
	}
	if intent.CheckVector != intent.vector() || intent.Check.TreeID != intent.vector() || intent.Check.Command != s.Plan.Check.Command || !intent.Check.Passed || intent.Check.OutsideSandbox != settings.ChecksOutsideSandbox {
		result, err := e.checkCompositeDelivery(ctx, s, intent)
		if err != nil {
			return e.holdMultiDelivery(ctx, s, intent, err)
		}
		if !result.Passed {
			return e.holdMultiDelivery(ctx, s, intent, checkFailure(result))
		}
		intent.Check, intent.CheckVector = result, intent.vector()
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
	}
	if intent.Review.Review == nil {
		if err := e.acceptMultiDelivery(ctx, s, intent, packet); err != nil {
			return err
		}
		if s.MultiDelivery == nil || hasOpenQuestion(s) {
			return nil
		}
	}
	if intent.Review.Review.Verdict != "accept" || intent.Review.Review.Milestone != intent.Milestone || intent.Review.Review.Revision != intent.Revision {
		return workspace.ErrStale
	}
	err = e.cfg.Store.WithProjectInputFence(ctx, s.ChannelID, func() error {
		if err := e.reconcileQuestions(ctx, s); err != nil {
			return err
		}
		inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
		if err != nil {
			return err
		}
		for _, input := range inputs {
			if input.ChannelID == s.ChannelID && !isNonWorkInput(input) && !intent.deferInput(input) {
				return errInputPending
			}
		}
		if s.Control != "" || hasOpenQuestion(s) {
			return errInputPending
		}
		latest, err := e.cfg.Store.ProjectWorkspace(ctx, s.RequesterID, s.ProjectID)
		if err != nil {
			return err
		}
		if latest.ChecksOutsideSandbox != intent.Check.OutsideSandbox {
			return targetRetry(fmt.Errorf("project check mode changed: %w", workspace.ErrStale))
		}
		if err := e.preflightMultiDelivery(ctx, s, intent); err != nil {
			return err
		}
		for i := range intent.Members {
			item := &intent.Members[i]
			if item.Candidate == nil || item.Published {
				continue
			}
			if err := e.preflightMultiDelivery(ctx, s, intent); err != nil {
				return err
			}
			status, err := e.cfg.Workspaces.Publish(ctx, s.Members[i].Repository, *item.Candidate)
			if err != nil {
				return err
			}
			if status.Status != workspace.Published {
				return targetRetry(fmt.Errorf("%s: %s: %w", s.Members[i].Name, status.Reason, workspace.ErrPending))
			}
			item.Published = true
			if err := e.save(ctx, s, ""); err != nil {
				return err
			}
		}
		return e.preflightMultiDelivery(ctx, s, intent)
	})
	if err != nil {
		return e.holdMultiDelivery(ctx, s, intent, err)
	}
	return e.finishMultiDelivery(ctx, s, intent)
}

func (e *Engine) preflightMultiDelivery(ctx context.Context, s *projectState, intent *multiDeliveryIntent) error {
	// Compare the entire checked vector before every write.
	for i, item := range intent.Members {
		target, err := e.cfg.Workspaces.DeliveryTarget(ctx, s.Members[i].Repository)
		if err != nil {
			return targetRetry(fmt.Errorf("%s: %w", s.Members[i].Name, err))
		}
		expected := item.Target
		if item.Published {
			expected = item.Checked
		}
		if target != expected {
			return targetRetry(fmt.Errorf("%s: %w", s.Members[i].Name, workspace.ErrStale))
		}
		if item.Candidate != nil && !item.Published {
			ready, err := e.cfg.Workspaces.Recover(ctx, s.Members[i].Repository, *item.Candidate)
			if err != nil {
				return err
			}
			if s.correctMilestoneActive() {
				paths, err := e.cfg.Workspaces.DeliveryPaths(ctx, s.Members[i].Repository, *item.Candidate)
				if err != nil {
					return err
				}
				if hasProjectInstructionEdits(paths) {
					return errCorrectionInstructionEdit
				}
			}
			if ready.Status != workspace.Ready {
				return fmt.Errorf("%s: %s", s.Members[i].Name, ready.Reason)
			}
		}
	}
	return nil
}

func multiFolderRows(s *projectState, intent *multiDeliveryIntent) []store.DeliveryFolder {
	var folders []store.DeliveryFolder
	for i, item := range intent.Members {
		if item.Candidate == nil {
			continue
		}
		member := s.Members[i]
		folders = append(folders, store.DeliveryFolder{ID: member.ID, Name: member.Name, Path: member.Repository.Folder, Commit: item.Candidate.Candidate, Pending: !item.Published})
	}
	return folders
}

func multiDeliveryKey(intent *multiDeliveryIntent) string {
	return fmt.Sprintf("multi-delivery:%d:%d", intent.Milestone, intent.Revision)
}

func (e *Engine) holdMultiDelivery(ctx context.Context, s *projectState, intent *multiDeliveryIntent, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	folders := multiFolderRows(s, intent)
	if len(folders) == 0 {
		return cause
	}
	labels := []string{}
	for _, folder := range folders {
		if folder.Pending {
			labels = append(labels, "Delivery to "+folder.Name+" is on hold")
		} else {
			labels = append(labels, "Agent Chat delivered commit "+folder.Commit+" to "+folder.Name)
		}
	}
	text := strings.Join(labels, ". ") + "."
	var hold *multiTargetHold
	if errors.As(cause, &hold) && intent.Review.Review != nil {
		text += " Agent Chat will retry when the folders are ready."
	}
	key := multiDeliveryKey(intent)
	return errors.Join(cause, e.cfg.Store.SavePartialDelivery(ctx, s.RequesterID, store.DeliveryInput{ChannelID: s.ChannelID, RequesterID: s.RequesterID, Folder: s.Repository.Folder, Milestone: intent.Milestone, Title: s.Plan.Milestone.Title, Text: text, Folders: folders}, key))
}

func (e *Engine) finishMultiDelivery(ctx context.Context, s *projectState, intent *multiDeliveryIntent) error {
	folders := multiFolderRows(s, intent)
	if len(folders) == 0 {
		return errors.New("no changed repository to deliver")
	}
	if err := e.validateMultiLaunch(ctx, s, intent, intent.Review.Review); err != nil {
		// The milestone remains delivered; a stale artifact cannot become a launch target.
		intent.Review.Review.Launch = nil
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
	}
	first := folders[0].Commit
	var changed []string
	for i, item := range intent.Members {
		if item.Candidate == nil {
			continue
		}
		member := &s.Members[i]
		paths, err := e.cfg.Workspaces.DeliveryPaths(ctx, member.Repository, *item.Candidate)
		if err != nil {
			return err
		}
		for _, path := range paths {
			changed = append(changed, member.Name+"/"+path)
		}
	}
	if _, err := e.cfg.Store.SaveDelivery(ctx, s.RequesterID, store.DeliveryInput{ProjectID: s.ProjectID, ChannelID: s.ChannelID, RequesterID: s.RequesterID, Folder: s.Repository.Folder, Commit: first, PartialKey: multiDeliveryKey(intent), Title: s.Plan.Milestone.Title, Text: intent.Review.Review.Summary, Milestone: intent.Milestone, Total: len(s.Roadmap), TryIt: []string{s.Plan.Milestone.TryIt}, Done: intent.Review.Done, Check: e.deliveryCheck(intent.Check), Launch: intent.Review.Review.Launch, Folders: folders, ChangedFiles: changed}); err != nil {
		return err
	}
	for i, item := range intent.Members {
		if item.Candidate == nil {
			continue
		}
		s.Members[i].Anchor = item.Candidate.Tip
		if i == 0 {
			s.Anchor = item.Candidate.Tip
		}
		s.Cleanup = append(s.Cleanup, settled(item.Candidate.Worktree, item.Candidate.Candidate))
	}
	learningMembers := make([]learningMember, 0, len(s.Members))
	for i, item := range intent.Members {
		learningMembers = append(learningMembers, learningMember{Name: s.Members[i].Name, Commit: item.Checked})
	}
	if err := e.queueLearning(s, intent.CheckVector, learningMembers...); err != nil {
		if postErr := e.post(ctx, s, "The milestone is delivered. Its skill learning snapshot could not be saved."); postErr != nil {
			return errors.Join(err, postErr)
		}
	}
	s.MultiDelivery = nil
	s.LearningEvidence, s.LearningCorrections = nil, nil
	s.Done = intent.Review.Done
	if intent.Review.Plan != nil {
		applyRevision(s, *intent.Review.Plan)
		s.Turns = 0
		s.Allowance = 3*len(s.Plan.Parts) + 6
		s.StallRestarts, s.MechanicalRepairs = 0, 0
	}
	s.Parked = hasOpenQuestion(s)
	if err := e.save(ctx, s, ""); err != nil {
		return err
	}
	if intent.Review.Plan != nil {
		if err := e.projectPlan(ctx, s); err != nil {
			return err
		}
	}
	if s.Done || s.Parked {
		e.releaseLead(s.ProjectID)
	}
	return e.flushCleanup(ctx, s)
}
