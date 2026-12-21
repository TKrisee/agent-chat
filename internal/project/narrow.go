package project

import (
	"context"
	"errors"
	"os"

	"github.com/TKrisee/agent-chat/internal/checks"

	"github.com/TKrisee/agent-chat/internal/workspace"
)

func (e *Engine) captureNarrow(ctx context.Context, tree workspace.Worktree, in intake, marker string) (*narrowCapture, error) {
	paths, err := e.cfg.Workspaces.ChangedPaths(ctx, tree)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		if err := e.cfg.Workspaces.Remove(ctx, tree); err != nil {
			return nil, err
		}
		if in.Plan != nil {
			for i := range in.Plan.Parts {
				in.Plan.Parts[i].Narrow = false
			}
		}
		return nil, os.Remove(marker)
	}
	if in.Route != "new" || in.Plan == nil || len(in.Plan.Parts) != 1 || !in.Plan.Parts[0].Narrow {
		return nil, errors.New("planning turn changed the detached checkout without a narrow plan; edits were preserved")
	}
	if planUsesCorrect(in.Plan) && hasProjectInstructionEdits(paths) {
		return nil, errCorrectionInstructionEdit
	}
	part := in.Plan.Parts[0]
	commit, err := e.cfg.Workspaces.Capture(ctx, tree, paths, "Narrow part: "+part.Title)
	if err != nil {
		return nil, err
	}
	return &narrowCapture{Tree: tree, Commit: commit, PartID: part.ID}, nil
}

// verifiedLegacyNarrow is used only for a pre-upgrade intent already recorded by the old publisher.
func verifiedLegacyNarrow(s *projectState, intent *deliveryIntent) bool {
	n := s.NarrowEvidence
	if !intent.Review.Done || intent.Review.Review != nil || n == nil || !n.SingleTurn || s.Plan.Revision != 1 || s.Plan.Milestone.Number != 1 || len(s.Roadmap) != 1 ||
		len(s.Plan.Parts) != 1 || s.Plan.Parts[0].ID != n.PartID || !s.Plan.Parts[0].Narrow ||
		len(s.InFlight) != 0 || s.Quarantine != "" || s.Control != "" {
		return false
	}
	part, ok := s.Completed[n.PartID]
	return ok && part.AttemptHead == n.Commit && part.Attempt.Identity == n.Tree.Identity &&
		part.Check.Passed && part.Check.TreeID == part.Integration.Commit &&
		intent.Candidate.Tip == part.Integration.Commit && intent.Candidate.Anchor == n.Tree.Base
}

func verifiedWorkerNarrow(s *projectState, candidate workspace.Delivery, final checks.Result) bool {
	if len(s.Members) > 1 || !s.AllowCheckedDelivery || s.Repository.AppCreated || s.Plan.Revision != 1 || s.Plan.Milestone.Number != 1 ||
		len(s.Plan.Parts) != 1 || len(s.Roadmap) != 1 || len(s.Completed) != 1 ||
		s.Turns != 1 || s.StallRestarts != 0 || s.MechanicalRepairs != 0 || s.RecheckRequested ||
		len(s.InFlight) != 0 || s.Quarantine != "" || s.Control != "" || hasOpenQuestion(s) {
		return false
	}
	paths := namedPaths(s.Request)
	if len(paths) != 1 || paths[0] != s.Repository.Folder {
		return false
	}
	spec := s.Plan.Parts[0]
	if !spec.Narrow || spec.Prepare != nil || len(spec.Dependencies) != 0 ||
		superficialCheck(spec.Check.Command) {
		return false
	}
	part, ok := s.Completed[spec.ID]
	if !ok || !part.WorkerObservedProof || part.NarrowWorkerCheck == nil || part.AttemptNumber != 1 ||
		part.AttemptHead == "" || part.Attempt.Project != s.Repository ||
		part.Attempt.Base != s.Anchor || part.Integration.Worktree.Base != s.Anchor ||
		candidate.Anchor != s.Anchor || candidate.Parent != s.Anchor ||
		candidate.Tip != part.Integration.Commit {
		return false
	}
	return successfulNarrowCheck(*part.NarrowWorkerCheck, part.AttemptHead, spec.Check.Command) &&
		successfulNarrowCheck(part.Check, part.AttemptHead, spec.Check.Command) &&
		successfulNarrowCheck(final, candidate.Candidate, spec.Check.Command)
}

func successfulNarrowCheck(check checks.Result, commit, command string) bool {
	return commit != "" && command != "" && check.TreeID == commit && check.Command == command &&
		check.Passed && check.ExitCode != nil && *check.ExitCode == 0
}
