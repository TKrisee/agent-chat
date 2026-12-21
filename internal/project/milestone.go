package project

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func (e *Engine) execute(ctx context.Context, s *projectState) error {
	if unsafeOnRestart(s) {
		s.Parked = true
		return errors.Join(e.save(ctx, s, ""), e.progress(ctx, s, "blocked", "Provider worktree quarantined"))
	}
	if err := e.reconcileQuestions(ctx, s); err != nil {
		return err
	}
	if hasOpenQuestion(s) {
		s.Parked = true
		return errors.Join(e.save(ctx, s, ""), e.progress(ctx, s, "waiting", "Waiting for your answer"), e.flushCleanup(ctx, s))
	}
	if !s.WakeAt.IsZero() && !time.Now().Before(s.WakeAt) && s.Control == "" {
		s.WakeAt = time.Time{}
		if s.MultiDelivery != nil && s.Hold == "target" {
			s.Hold = ""
		}
		s.Parked = false
		return e.save(ctx, s, "")
	}
	if s.Done || s.Parked {
		return e.flushCleanup(ctx, s)
	}
	if err := e.executeMilestone(ctx, s); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.Parked = true
		if errors.Is(err, errInputPending) {
			s.Hold = "input"
			status := "Queued input must be reviewed before delivery"
			if s.MultiDelivery != nil {
				s.MultiDelivery.ResumeBefore = 0
				s.WakeAt = time.Time{}
				status = "New messages are queued. Resume to finish the held delivery before handling them."
			}
			return errors.Join(err, e.save(ctx, s, ""), e.progress(ctx, s, "waiting", status))
		}
		var held *multiTargetHold
		if errors.As(err, &held) && s.MultiDelivery != nil && s.MultiDelivery.Review.Review != nil && s.Control == "" && s.Quarantine == "" {
			s.Hold = "target"
			s.WakeAt = time.Now().Add(multiTargetRetryInterval)
			if err := e.save(ctx, s, ""); err != nil {
				return err
			}
			return e.cfg.Store.SetProjectProgress(ctx, s.RequesterID, s.ProjectID, store.ProjectProgress{
				Status: "blocked", StatusText: "Waiting for clean project folders", Detail: learningTail(held.Error()), Rev: s.Plan.Revision,
				Milestone: &store.MilestoneSummary{Index: s.Plan.Milestone.Number, Total: len(s.Roadmap), Title: s.Plan.Milestone.Title},
			})
		}
		var disk *storageHold
		if errors.As(err, &disk) {
			return e.waitForStorage(ctx, s, disk)
		}
		if handled, waitErr := e.waitForProvider(ctx, s, err); handled {
			return waitErr
		}
		if handled, repairErr := e.repairMechanicalFailure(ctx, s, err); handled {
			if repairErr == nil {
				return nil
			}
			err = errors.Join(err, repairErr)
		}
		if (s.Delivery != nil || s.MultiDelivery != nil) && s.Hold == "" {
			s.Hold = "target"
		}
		brief := "The milestone is paused. Review the details before resuming."
		if hint := e.sandboxSettingsHint(ctx, s, err); hint != "" {
			brief += " " + hint
		}
		detail := learningTail(err.Error())
		journalErr := e.save(ctx, s, "")
		viewErr := e.cfg.Store.SetProjectProgress(ctx, s.RequesterID, s.ProjectID, store.ProjectProgress{
			Status: "blocked", StatusText: brief, Detail: detail, Rev: s.Plan.Revision,
			Milestone: &store.MilestoneSummary{Index: s.Plan.Milestone.Number, Total: len(s.Roadmap), Title: s.Plan.Milestone.Title},
		})
		_, postErr := e.cfg.Store.SendAppMessage(ctx, s.RequesterID, store.AppMessageInput{
			ChannelID: s.ChannelID, RequesterID: s.RequesterID, Text: brief, Detail: detail,
		})
		return errors.Join(err, journalErr, viewErr, postErr)
	}
	return nil
}

func (e *Engine) executeMilestone(ctx context.Context, s *projectState) error {
	if err := e.finishWaveUpdate(ctx, s); err != nil {
		return err
	}
	if s.Parked {
		return nil
	}
	if err := e.finishRevision(ctx, s); err != nil {
		return err
	}
	if err := e.flushCleanup(ctx, s); err != nil {
		return err
	}
	if s.Delivery != nil {
		return e.publish(ctx, s)
	}
	if err := e.flushMultiChecks(ctx, s); err != nil {
		return err
	}
	if s.MultiDelivery != nil {
		return e.publishMultiDelivery(ctx, s, "")
	}

	_, clearSetup := e.activity(ctx, "App", "App preparing the milestone", s.ChannelID)
	defer clearSetup()
	if err := e.projectPlan(ctx, s); err != nil {
		return err
	}
	if err := e.progress(ctx, s, "running", "Building milestone"); err != nil {
		return err
	}
	tip, err := e.cfg.Workspaces.InternalTip(ctx, s.Repository)
	if err != nil {
		return err
	}
	packet, err := e.contextPacket(ctx, s, tip)
	if err != nil {
		return err
	}
	clearSetup()
	if err := e.runParts(ctx, s, packet); err != nil {
		return err
	}
	if s.Parked {
		return nil
	}
	if len(s.Members) > 1 {
		return e.reviewMultiDelivery(ctx, s, packet)
	}
	tip, err = e.cfg.Workspaces.InternalTip(ctx, s.Repository)
	if err != nil {
		return err
	}

	candidate, err := e.cfg.Workspaces.PrepareDelivery(ctx, s.Repository, s.Anchor, tip, s.Plan.Milestone.Title)
	if err != nil {
		return err
	}
	var check checks.Result
	var workerProof *checks.Result
	if len(s.Plan.Parts) == 1 {
		part := s.Plan.Parts[0]
		receipt, ok := s.Completed[part.ID]
		if !ok || !receipt.WorkerObservedProof || !successfulNarrowCheck(receipt.Check, receipt.AttemptHead, part.Check.Command) {
			return errors.New("one-part milestone needs successful worker-observed check proof")
		}
		workerTree, err := e.cfg.Workspaces.CommitTree(ctx, s.Repository, receipt.AttemptHead)
		if err != nil {
			return err
		}
		candidateTree, err := e.cfg.Workspaces.CommitTree(ctx, s.Repository, candidate.Candidate)
		if err != nil {
			return err
		}
		if workerTree != candidateTree {
			return errors.New("checked files changed in the delivery candidate; send a new project request to reconcile and recheck them")
		}
		proof := receipt.Check
		workerProof = &proof
		check = proof
		check.TreeID = candidate.Candidate
	} else if !s.Plan.MergedCheckSkipped {
		check, err = e.checkMergedWarm(ctx, s, candidate.Candidate, s.Plan.Check)
		if err != nil {
			return err
		}
		if !check.Passed {
			if err := e.noteWorkspaceCheckFailure(ctx, s, "merged", check); err != nil {
				return err
			}
			return checkFailure(check)
		}
		if check.TreeID != candidate.Candidate {
			return errors.New("milestone check did not verify the exact delivery candidate")
		}
	}
	if verifiedWorkerNarrow(s, candidate, check) {
		inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
		if err != nil {
			return err
		}
		pending := false
		for _, input := range inputs {
			if input.ChannelID == s.ChannelID && !isNonWorkInput(input) {
				pending = true
				break
			}
		}
		if !pending {
			s.Delivery = &deliveryIntent{Candidate: candidate, NarrowVerified: true, Check: check, WorkerProof: workerProof}
			if err := e.save(ctx, s, ""); err != nil {
				return err
			}
			return e.publish(ctx, s)
		}
	}
	if err := e.progress(ctx, s, "running", "Reviewing checked milestone"); err != nil {
		return err
	}
	packet, err = e.contextPacket(ctx, s, tip)
	if err != nil {
		return err
	}

	channel, err := e.lead(ctx, s, filepath.Dir(packet), candidate.Worktree.Path)
	if err != nil {
		return err
	}
	if provider, _ := actualChoice(channel, ""); provider == "claude" {
		defer e.releaseLead(s.ProjectID)
	}

	evidence := fmt.Sprintf("The verified check %q succeeded; output:\n%s\n%s", check.Command, check.Stdout, check.Stderr)
	if len(s.Plan.Parts) > 1 && s.Plan.MergedCheckSkipped {
		evidence = "No merged check was selected. Each part has its own worker-observed check; do not claim the merged candidate was checked."
	}
	prompt := fmt.Sprintf("Review milestone %d revision %d against the candidate at %s (commit %s). Context: %s. %s\nReturn review with the exact current revision. On acceptance include launch only for a verified local artifact or a supported local server. Otherwise set launch to null. On accept and remaining milestones, return the very next plan with revision+1, current based_on_revision and all new parts in changes.add. On final success use done=true and plan=null. On rework return a new revision of the same milestone.",
		s.Plan.Milestone.Number, s.Plan.Revision, candidate.Worktree.Path, candidate.Candidate, packet, evidence)
	var output leadTurn
	if err := e.askLead(ctx, channel, s, "Reviewing milestone", prompt, &output, func() error {
		if err := validateReview(s, output); err != nil {
			return err
		}
		return validateLaunchReview(candidate.Worktree.Path, output.Review)
	}); err != nil {
		return err
	}
	if err := e.saveQuestions(ctx, s, output.Questions, fmt.Sprintf("review:%d:%s", s.Plan.Revision, candidate.Candidate)); err != nil {
		return err
	}
	if err := e.replies(ctx, s, output, "review:"+candidate.Candidate, store.Message{}); err != nil {
		return err
	}
	if output.Review.Verdict == "rework" {
		if err := e.stageRevision(ctx, s, *output.Plan); err != nil {
			return err
		}
		s.Cleanup = append(s.Cleanup, settled(candidate.Worktree, candidate.Candidate))
		applyRevision(s, *output.Plan)
		s.Parked = hasOpenQuestion(s)
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
		if err := e.projectPlan(ctx, s); err != nil {
			return err
		}
		return e.flushCleanup(ctx, s)
	}
	if e.chatterMode(ctx, s.RequesterID) == "chatty" {
		e.sendChatter(ctx, s, "", "chatter:review:"+candidate.Candidate, "The checked work looks good.", leadAuthor(s))
	}
	s.Delivery = &deliveryIntent{Candidate: candidate, Review: output, Check: check, WorkerProof: workerProof, NoMergedCheck: len(s.Plan.Parts) > 1 && s.Plan.MergedCheckSkipped}
	if err := e.save(ctx, s, ""); err != nil {
		return err
	}
	if hasOpenQuestion(s) {
		return nil
	}
	return e.publish(ctx, s)
}

func validateReview(state *projectState, output leadTurn) error {
	if output.Image != nil {
		return errors.New("review cannot request an operator-only image")
	}
	current := state.Plan
	review := output.Review
	if review == nil || review.Milestone != current.Milestone.Number || review.Revision != current.Revision ||
		strings.TrimSpace(review.Summary) == "" {
		return errors.New("review must name the exact checked milestone and revision")
	}
	last := current.Milestone.Number == len(state.Roadmap)
	switch review.Verdict {
	case "accept":
		if last {
			if output.Done && output.Plan == nil {
				return nil
			}
			return errors.New("final acceptance requires done=true and plan=null")
		}
		if output.Done || output.Plan == nil {
			return errors.New("acceptance requires the next milestone plan")
		}
		return validatePlan(*output.Plan, &current, state.Roadmap[current.Milestone.Number])
	case "rework":
		if output.Done || output.Plan == nil {
			return errors.New("rework requires a revised current milestone")
		}
		return validatePlan(*output.Plan, &current, state.Roadmap[current.Milestone.Number-1])
	default:
		return errors.New("review verdict must be accept or rework")
	}
}

func applyRevision(s *projectState, next plan) {
	s.NarrowEvidence = nil
	if s.Narrow != nil {
		retain(s, s.Narrow.Tree)
		s.Narrow = nil
	}
	s.RecheckRequested = false
	kept := map[string]partReceipt{}
	attempts := map[string]workspace.Worktree{}
	pins := map[string][]skills.Selection{}
	for _, id := range next.Changes.Keep {
		if receipt, ok := s.Completed[id]; ok {
			kept[id] = receipt
		}
		if tree, ok := s.Attempts[id]; ok {
			attempts[id] = tree
		}
		if selected, ok := s.PartSkills[id]; ok {
			pins[id] = selected
		}
	}
	for id, tree := range s.Attempts {
		if _, ok := attempts[id]; !ok {
			s.Retained = append(s.Retained, tree)
		}
	}
	s.Completed = kept
	s.Attempts = attempts
	s.PartSkills = pins
	if next.Workspace == nil {
		next.Workspace = s.Plan.Workspace
	}
	s.Plan = next
}

func (e *Engine) publish(ctx context.Context, s *projectState) error {
	intent := s.Delivery
	if intent.WorkerProof != nil {
		if len(s.Plan.Parts) != 1 {
			return errors.New("worker proof belongs to a different milestone")
		}
		part := s.Plan.Parts[0]
		receipt, ok := s.Completed[part.ID]
		if !ok || !receipt.WorkerObservedProof || !successfulNarrowCheck(*intent.WorkerProof, receipt.AttemptHead, part.Check.Command) {
			return errors.New("worker proof is stale")
		}
		workerTree, err := e.cfg.Workspaces.CommitTree(ctx, s.Repository, receipt.AttemptHead)
		if err != nil {
			return err
		}
		candidateTree, err := e.cfg.Workspaces.CommitTree(ctx, s.Repository, intent.Candidate.Candidate)
		if err != nil {
			return err
		}
		if workerTree != candidateTree {
			return errors.New("checked files changed in the delivery candidate; send a new project request to reconcile and recheck them")
		}
	}
	if intent.NoMergedCheck {
		if len(s.Plan.Parts) < 2 || !s.Plan.MergedCheckSkipped || len(s.Completed) != len(s.Plan.Parts) {
			return errors.New("unchecked milestone no longer matches its plan")
		}
		tipRecorded := false
		for _, part := range s.Plan.Parts {
			receipt, ok := s.Completed[part.ID]
			if !ok || !receipt.WorkerObservedProof || !successfulNarrowCheck(receipt.Check, receipt.AttemptHead, part.Check.Command) {
				return errors.New("milestone is missing worker-observed proof")
			}
			if receipt.Integration.Commit == intent.Candidate.Tip {
				tipRecorded = true
			}
		}
		if !tipRecorded || intent.Candidate.Anchor != s.Anchor {
			return errors.New("unchecked candidate does not match the recorded integration")
		}
	} else if !intent.Check.Passed || intent.Check.TreeID != intent.Candidate.Candidate {
		return errors.New("delivery candidate has no matching successful check receipt")
	}
	if intent.NarrowVerified {
		if !verifiedLegacyNarrow(s, intent) && (intent.WorkerProof == nil || !verifiedWorkerNarrow(s, intent.Candidate, intent.Check)) {
			return errors.New("narrow delivery evidence is stale")
		}
	} else if intent.Review.Review == nil || intent.Review.Review.Verdict != "accept" ||
		intent.Review.Review.Revision != s.Plan.Revision || intent.Review.Review.Milestone != s.Plan.Milestone.Number {
		return errors.New("delivery candidate belongs to a stale review")
	}
	changedFiles, err := e.cfg.Workspaces.DeliveryPaths(ctx, s.Repository, intent.Candidate)
	if err != nil {
		return err
	}
	if s.correctMilestoneActive() && hasProjectInstructionEdits(changedFiles) {
		return errCorrectionInstructionEdit
	}
	result, err := e.cfg.Workspaces.Recover(ctx, s.Repository, intent.Candidate)
	if err != nil {
		return err
	}
	// A send and a new local publication have one order. Reconciliation of a
	// committed candidate does not need to discard later operator input.
	if result.Status != workspace.Published {
		if s.Control != "" || s.Quarantine != "" || s.Hold == "target" || hasOpenQuestion(s) {
			return errors.New("delivery is held")
		}
		err = e.cfg.Store.WithProjectInputFence(ctx, s.ChannelID, func() error {
			if err := e.reconcileQuestions(ctx, s); err != nil {
				return err
			}
			if hasOpenQuestion(s) {
				return errInputPending
			}
			inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
			if err != nil {
				return err
			}
			for _, input := range inputs {
				if input.ChannelID == s.ChannelID && !isNonWorkInput(input) {
					return errInputPending
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			result, err = e.cfg.Workspaces.Publish(ctx, s.Repository, intent.Candidate)
			return err
		})
		if err != nil {
			return err
		}
	}
	if result.Status != workspace.Published {
		return fmt.Errorf("checked delivery is pending: %s", result.Reason)
	}
	p := s.Plan
	done := intent.NarrowVerified || intent.Review.Done
	title := p.Milestone.Title
	summary := "The requested change is ready."
	var launch *store.LaunchSpec
	if !intent.NarrowVerified {
		summary = intent.Review.Review.Summary
		launch = intent.Review.Review.Launch

	}

	if _, err := e.cfg.Store.SaveDelivery(ctx, s.RequesterID, store.DeliveryInput{
		ProjectID: s.ProjectID, ChannelID: s.ChannelID, RequesterID: s.RequesterID,
		Folder: s.Repository.Folder, Commit: intent.Candidate.Candidate, Title: title, Text: summary,
		Milestone: p.Milestone.Number, Total: len(s.Roadmap), TryIt: []string{p.Milestone.TryIt}, Done: done,
		Check: deliveryReceipt(e, intent), ChangedFiles: changedFiles, Launch: launch, MergedCheckSkipped: intent.NoMergedCheck,
	}); err != nil {
		return err
	}
	if err := e.queueLearning(s, intent.Candidate.Candidate); err != nil {
		if postErr := e.post(ctx, s, "The milestone is delivered. Its skill learning snapshot could not be saved."); postErr != nil {
			return errors.Join(err, postErr)
		}
	}
	s.LearningEvidence, s.LearningCorrections = nil, nil
	s.Cleanup = append(s.Cleanup, settled(intent.Candidate.Worktree, intent.Candidate.Candidate))
	s.Anchor = intent.Candidate.Tip
	s.Delivery = nil
	if s.correctMilestoneActive() {
		e.releaseLead(s.ProjectID)
	}
	s.Done = done
	if intent.Review.Plan != nil {
		applyRevision(s, *intent.Review.Plan)
		s.Turns = 0
		s.Allowance = 3*len(s.Plan.Parts) + 6
		s.StallRestarts = 0
		s.MechanicalRepairs = 0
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

func (e *Engine) followUp(ctx context.Context, s *projectState, message store.Message) error {
	if s.Control != "" {
		return errors.New("project is paused")
	}
	if unsafeOnRestart(s) {
		s.Parked = true
		return errors.Join(e.save(ctx, s, ""), e.progress(ctx, s, "blocked", "Provider worktree quarantined"))
	}
	if s.WaveUpdate != nil && s.WaveUpdate.MessageID == message.ID {
		return e.finishWaveUpdate(ctx, s)
	}
	if err := e.finishWaveUpdate(ctx, s); err != nil {
		return err
	}
	if err := e.finishRevision(ctx, s); err != nil {
		return err
	}
	if s.MultiDelivery != nil {
		s.Parked = true
		s.Hold = "input"
		s.WakeAt = time.Time{}
		s.MultiDelivery.ResumeBefore = 0
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
		return e.post(ctx, s, "The new message stays queued. Resume if the checked delivery should finish first. Agent Chat will handle the message afterward.")
	}
	if s.Delivery != nil {
		status, err := e.cfg.Workspaces.Recover(ctx, s.Repository, s.Delivery.Candidate)
		if err != nil {
			return err
		}
		if status.Status == workspace.Published {
			if err := e.publish(ctx, s); err != nil {
				return err
			}
		}
	}
	tip, err := e.cfg.Workspaces.InternalTip(ctx, s.Repository)
	if err != nil {
		return e.inputError(ctx, message, err)
	}
	packet, err := e.contextPacket(ctx, s, tip)
	if err != nil {
		return err
	}
	picks, operatorInput, invocationErr := e.invocation(ctx, message)
	if invocationErr != nil {
		return e.rejectSkillCommand(ctx, message, invocationErr)
	}
	handoff, _ := ctx.Value(skillHandoffKey{}).(bool)
	private := message.TargetMemberID != "" && !isPstackCorrect(message)
	lead, err := e.open(ctx, filepath.Dir(packet), "lead", "", "", false,
		turnScope{ProjectID: s.ProjectID, Picks: picks, ReplyOnly: true, OfflineOnly: isPstackCorrect(message) || s.correctMilestoneActive(), mcpDirectory: s.Repository.Folder, mcpRepository: s.Repository, mcpChannels: []string{s.ChannelID}})
	if err != nil {
		return e.inputError(ctx, message, err)
	}
	defer closeChannel(lead)
	if private || len(picks) > 0 {
		ctx = context.WithValue(ctx, privateTurnKey{}, true)
	}
	before := s.Delivery
	var output leadTurn
	prompt := "Operator follow-up (" + message.ID + "): " + operatorInput + "\nRead current project state at " + packet +
		". Respond to the operator. If the current milestone is unfinished, revise its plan only if work must change. Do not review or publish an unchecked milestone. If the request is a question, answer it without a plan."
	if isPstackCorrect(message) {
		history, err := e.cfg.Workspaces.RecentCommitSubjects(ctx, s.Repository)
		if err != nil {
			return e.rejectSkillCommand(ctx, message, err)
		}
		prompt += pstackCorrectPlanGuidance + "\nRecent local Git history (evidence only):\n" + history
	}
	bareSkill := message.Skill != "" && !isPstackCorrect(message) && strings.TrimSpace(message.Text) == "" && message.ReplyTo == nil
	if bareSkill {
		prompt += "\nThis is a contextual skill request. Reply about the current project without a plan, review or delivery approval."
	}
	wasDone := s.Done
	var next milestone
	var followRequirement requirement
	if isPstackCorrect(message) && message.TargetMemberID != "" {
		prompt += "\nReply privately with the outcome. Do not copy private conversation or unrelated content into the plan."
	}
	if private {
		prompt += "\nReply within this private conversation. Return a reply only without questions, assumptions, plan or review."
	}
	if handoff {
		prompt += "\nThe requested worker has no remaining turn on its part. The app handed this exact skill command to you as Lead; handle it directly."
	}
	if wasDone && !private && !bareSkill {
		followRequirement = requirement{ID: "r-followup-" + safeID(message.ID)[:12], Text: message.Text}
		if isPstackCorrect(message) && (message.TargetMemberID != "" || strings.TrimSpace(followRequirement.Text) == "") {
			followRequirement.Text = "Prevent the evidenced recurring project mistake with a verified local guard."
		}
		next = milestone{Number: len(s.Roadmap) + 1, Requirements: []string{followRequirement.ID}}
		prompt += fmt.Sprintf("\nThe previous roadmap is complete. For requested edits, return a plan for new milestone %d, based on revision %d with revision %d and requirement ID %s representing this operator request. Put all new parts in changes.add. Do not review or set done until the app checks that new work.", next.Number, s.Plan.Revision, s.Plan.Revision+1, followRequirement.ID)
	}
	canRecheck := before != nil && s.Hold == "input" && !private && !bareSkill && !isPstackCorrect(message)
	if canRecheck {
		if isAnswer(message) {
			prompt += "\nThe operator answered a question blocking this delivery. Return either a re-review of the checked candidate or a corrected plan, unless another blocking question is necessary."
		}
		prompt += fmt.Sprintf("\nThe app previously checked candidate %s in %s. Ordinary chat is not a request to publish. If the new input materially changes it, submit a corrected current revision without review. If the same candidate still satisfies the request, explicitly re-review its exact current milestone/revision and return the normal review fields. A reply alone leaves it pending.", before.Candidate.Candidate, before.Candidate.Worktree.Path)
	} else if before != nil {
		prompt += "\nDelivery is held. Do not review or approve publication in this response; answer the question or revise the work. Only an explicit resume can retry the existing candidate."
	}
	ctx = context.WithValue(ctx, receiptKey{}, inputReceipt{message: message, recipient: "lead:" + s.ProjectID, handoff: handoff})

	err = e.askLead(ctx, lead, s, "Reviewing project message", prompt, &output, func() error {
		if output.Image != nil {
			return validateImageReply(output, message)
		}
		if bareSkill && (output.Plan != nil || output.Review != nil || output.Done) {
			return errors.New("a contextual skill request needs a reply without a new plan or delivery approval")
		}
		if isPstackCorrect(message) && message.TargetMemberID != "" && len(output.Replies) == 0 {
			return errors.New("a tagged correction needs a private lead reply")
		}
		if private && (len(output.Replies) == 0 || len(output.Questions) > 0 || len(output.Assumptions) > 0 || output.Plan != nil || output.Review != nil) {
			return errors.New("private lead chat requires a reply without changing project state")
		}
		if output.Review != nil {
			if !canRecheck {
				return errors.New("follow-up cannot approve this held delivery")
			}
			if err := validateReview(s, output); err != nil {
				return err
			}
			return validateLaunchReview(before.Candidate.Worktree.Path, output.Review)
		}
		if output.Done {
			return errors.New("follow-up cannot mark unfinished work done")
		}
		if canRecheck && isAnswer(message) && output.Plan == nil {
			for _, question := range output.Questions {
				if question.Blocking {
					return nil
				}
			}
			return errors.New("an answer blocking delivery requires a checked-candidate re-review or a corrected plan")
		}
		if output.Plan != nil {
			if isPstackCorrect(message) && !planUsesCorrect(output.Plan) {
				return errors.New("a correction plan must assign the correct skill to the part that prevents recurrence")
			}
			if s.Done {
				return validatePlan(*output.Plan, &s.Plan, next)
			}
			return validatePlan(*output.Plan, &s.Plan, s.Roadmap[s.Plan.Milestone.Number-1])
		}
		return nil
	})
	if err != nil {
		return e.inputError(ctx, message, err)
	}

	if output.Image != nil {
		return e.operatorImage(ctx, s, message, *output.Image)
	}
	if err := e.saveQuestions(ctx, s, output.Questions, "follow-up:"+message.ID); err != nil {
		return err
	}

	switch {
	case output.Review != nil && output.Review.Verdict == "accept":
		before.Review = output
		before.NarrowVerified = false
		s.Hold = ""
		s.Parked = hasOpenQuestion(s)
	case output.Plan != nil:
		if !wasDone {
			if err := e.stageRevision(ctx, s, *output.Plan); err != nil {
				return err
			}
		}
		if before != nil {
			s.Cleanup = append(s.Cleanup, settled(before.Candidate.Worktree, before.Candidate.Candidate))
		}
		s.Delivery = nil
		s.Hold = ""
		applyFollowUpPlan(s, *output.Plan, followRequirement, wasDone)
		if isPstackCorrect(message) {
			e.releaseLead(s.ProjectID)
			s.CorrectMilestone = output.Plan.Milestone.Number
		}
		if e.cfg.Skills != nil {
			s.LearningCorrections = append(s.LearningCorrections, learningTail(message.Text))
		}
		s.Parked = hasOpenQuestion(s)
	}
	if (before == nil || bareSkill) && s.Hold == "input" && !hasOpenQuestion(s) {
		s.Hold = ""
		s.Parked = false
	}
	s.Assumptions = append(s.Assumptions, output.Assumptions...)
	if err := e.replies(ctx, s, output, "input:"+message.ID, message); err != nil {
		return err
	}
	if err := e.save(ctx, s, message.ID); err != nil {
		return err
	}
	if output.Plan != nil && output.Review == nil || output.Review != nil && output.Review.Verdict == "rework" {
		if err := e.projectPlan(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func applyFollowUpPlan(s *projectState, next plan, r requirement, reopen bool) {
	if reopen {
		s.Requirements = append(s.Requirements, r)
		s.Roadmap = append(s.Roadmap, next.Milestone)
		s.Done = false
		s.Turns = 0
		s.Allowance = 3*len(next.Parts) + 6
		s.StallRestarts = 0
		s.MechanicalRepairs = 0
	}
	applyRevision(s, next)
}

func (e *Engine) askLead(ctx context.Context, channel runner.Channel, s *projectState, doing, prompt string, out *leadTurn, valid func() error) error {
	ctx, clear := e.activity(ctx, "Lead", "Lead "+strings.ToLower(doing), s.ChannelID)
	defer clear()
	ask := func(current runner.Channel) error {
		provider, model := actualChoice(current, "")
		if err := e.leadProgress(ctx, s, "running", doing, provider, model); err != nil {
			return err
		}
		policy, err := e.costFor(ctx, s.ProjectID)
		if err == nil {
			err = e.askValid(ctx, current, s, "LeadTurn", prompt+costGuidance(policy, e.costCatalog()), out, func() error {
				if err := validateQuestions(out.Questions); err != nil {
					return err
				}
				if err := valid(); err != nil {
					return err
				}
				if err := s.validateMemberPlan(out.Plan); err != nil {
					return err
				}
				if err := e.verifyPlanWarmFolders(ctx, s.Repository, out.Plan); err != nil {
					return err
				}
				return validatePlanCost(out.Plan, policy, e.costCatalog())
			})
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return errors.Join(err, e.leadProgress(closeCtx, s, "idle", "", provider, model))
	}
	err := ask(channel)
	if !errors.Is(err, runner.ErrChannelPolicyChanged) || !errors.Is(err, runner.ErrTurnNotDispatched) || ctx.Err() != nil {
		return err
	}
	e.leadMu.Lock()
	if e.leads[s.ProjectID] == channel {
		delete(e.leads, s.ProjectID)
		delete(e.leadMCP, s.ProjectID)
	}
	e.leadMu.Unlock()
	closeChannel(channel)
	fresh, err := runner.ReopenChannel(ctx, channel)
	if err != nil {
		return err
	}
	defer closeChannel(fresh)
	return ask(fresh)
}

func (e *Engine) progress(ctx context.Context, s *projectState, status, text string) error {
	return e.cfg.Store.SetProjectProgress(ctx, s.RequesterID, s.ProjectID, store.ProjectProgress{
		Status: status, StatusText: text, Rev: s.Plan.Revision,
		Milestone: &store.MilestoneSummary{Index: s.Plan.Milestone.Number, Total: len(s.Roadmap), Title: s.Plan.Milestone.Title},
	})
}

func (e *Engine) replies(ctx context.Context, s *projectState, output leadTurn, source string, message store.Message) error {
	if message.TargetMemberID != "" {
		var replies []string
		for _, reply := range output.Replies {
			if text := strings.TrimSpace(reply.Text); text != "" {
				replies = append(replies, text)
			}
		}
		if len(replies) == 0 {
			return errors.New("private lead reply must contain text")
		}
		return e.cfg.Store.SendTargetedMessage(ctx, s.RequesterID, store.TargetedMessageInput{
			ProjectID: s.ProjectID, SourceMessageID: message.ID, Text: strings.Join(replies, "\n\n"),
			Author: store.Author{ID: "lead:" + s.ProjectID, Name: "Lead", Kind: "lead", Provider: "codex"},
		})
	}
	for i, reply := range output.Replies {
		if strings.TrimSpace(reply.Text) != "" {
			if err := e.cfg.Store.SaveLeadReply(ctx, s.RequesterID, s.ProjectID, fmt.Sprintf("%s:%d", source, i), reply.Text); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) lead(ctx context.Context, s *projectState, path string, readRoots ...string) (runner.Channel, error) {
	e.consults.setLead(s)
	var records map[string]store.MCPRuntimeServer
	generation := "offline"
	if !s.correctMilestoneActive() {
		var err error
		records, generation, err = e.mcpConfig(ctx, s.ProjectID, "lead")
		if err != nil {
			return nil, err
		}
		generation = "normal:" + generation
	}
	e.leadMu.Lock()
	channel := e.leads[s.ProjectID]
	previousGeneration := e.leadMCP[s.ProjectID]
	e.leadMu.Unlock()
	if channel != nil {
		provider, _ := actualChoice(channel, "")
		if previousGeneration == generation && (provider != "claude" || len(readRoots) == 0) {
			return channel, nil
		}
		e.releaseLead(s.ProjectID)
	}
	asker := &consultAsker{lead: true, projectID: s.ProjectID}
	fresh, err := e.open(ctx, path, "lead", "high", "", false, turnScope{ProjectID: s.ProjectID, ReadRoots: readRoots, mcpDirectory: s.Repository.Folder, mcpRepository: s.Repository, mcpChannels: []string{s.ChannelID}, mcpRecords: records, OfflineOnly: s.correctMilestoneActive(), SkillQuery: s.Brief + "\n" + s.Plan.Milestone.Title + "\n" + skillStack(s.Repository.Folder), appTools: e.consultTools(nil, asker)})
	if err != nil {
		return nil, err
	}
	asker.set(actualChoice(fresh, ""))
	e.leadMu.Lock()
	e.leads[s.ProjectID] = fresh
	e.leadMCP[s.ProjectID] = generation
	e.leadMu.Unlock()
	return fresh, nil
}

func (e *Engine) releaseLead(id string) {
	e.leadMu.Lock()
	channel := e.leads[id]
	delete(e.leads, id)
	delete(e.leadMCP, id)
	e.leadMu.Unlock()
	if channel != nil {
		closeChannel(channel)
	}
}

func (e *Engine) closeLeads() {
	e.leadMu.Lock()
	channels := e.leads
	e.leads = map[string]runner.Channel{}
	e.leadMCP = map[string]string{}
	e.leadMu.Unlock()
	for _, channel := range channels {
		closeChannel(channel)
	}
}

// The combined check already ran on the integrated commit. Reuse it only when
// both checks would use the same command, timeout and no explicit prep recipe.
func hasEquivalentCombinedCheck(s *projectState, tip string, recipeCount int) bool {
	if recipeCount != 0 || len(s.Plan.Parts) != 1 || len(s.Completed) != 1 ||
		len(s.InFlight) != 0 || s.Quarantine != "" || s.Advance != nil ||
		s.WaveUpdate != nil || superficialCheck(s.Plan.Check.Command) {
		return false
	}
	part, ok := s.Completed[s.Plan.Parts[0].ID]
	return ok && part.CombinedCheckSpec != nil && *part.CombinedCheckSpec == s.Plan.Check &&
		part.Integration.Commit == tip && successfulNarrowCheck(part.Check, tip, s.Plan.Check.Command)
}

func deliveryReceipt(e *Engine, intent *deliveryIntent) *store.CheckSummary {
	if intent.NoMergedCheck {
		return nil
	}
	return e.deliveryCheck(intent.Check)
}
