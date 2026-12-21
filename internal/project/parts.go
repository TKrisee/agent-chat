package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type partResult struct {
	part            partSpec
	tree            workspace.Worktree
	commit, summary string
	provider, model string
	workerName      string
	check           checks.Result
	err             error
	attempt         int
	failures        []learningFailure
	firstCleanPass  bool
	observedProof   bool
	steered         bool
	reusable        bool
}

func readyParts(p plan, completed map[string]partReceipt) []partSpec {
	ready := []partSpec{}
	for _, part := range p.Parts {
		if _, ok := completed[part.ID]; ok {
			continue
		}
		canRun := true
		for _, dep := range part.Dependencies {
			_, ok := completed[dep]
			canRun = canRun && ok
		}
		if canRun {
			ready = append(ready, part)
		}
	}
	return ready
}

func (e *Engine) runParts(ctx context.Context, s *projectState, packet string) error {
	if unsafeOnRestart(s) {
		return errors.New("provider outcome is unverified; worker worktrees remain quarantined")
	}
	if len(s.WorkerHostScratch) != 0 {
		return errors.New("an app-run worker check did not confirm shutdown; its private checkout has been retained")
	}
	if s.Advance != nil {
		if err := e.finishPart(ctx, s); err != nil {
			return err
		}
	}
	if len(s.ActiveComposites) != 0 {
		changed := false
		for id, composite := range s.ActiveComposites {
			if s.Attempts[id].Composite != composite.Root {
				e.retirePartComposite(ctx, s, id, composite)
				changed = true
			}
		}
		if changed {
			if err := e.save(ctx, s, ""); err != nil {
				return err
			}
		}
	}
	if err := e.finishRoutedResults(ctx, s, packet); err != nil {
		return err
	}
	if s.Narrow != nil {
		// Pre-upgrade captured edits without a published checked intent are
		// retained, but only a real worker can prove work for new delivery.
		retain(s, s.Narrow.Tree)
		delete(s.Attempts, s.Narrow.PartID)
		s.Narrow, s.NarrowEvidence = nil, nil
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
	}
	for len(s.Completed) < len(s.Plan.Parts) {
		inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
		if err != nil {
			return err
		}
		for _, input := range inputs {
			if input.ChannelID == s.ChannelID && !isNonWorkInput(input) {
				return errInputPending
			}
		}
		wave := readyParts(s.Plan, s.Completed)
		if len(wave) == 0 {
			return errors.New("no runnable part remains in this plan")
		}
		if len(wave) > e.cfg.WorkerLimit {
			wave = wave[:e.cfg.WorkerLimit]
		}
		policy, err := e.costFor(ctx, s.ProjectID)
		if err != nil {
			return err
		}
		catalog := e.costCatalog()
		updated := false
		for i, part := range wave {
			assigned, err := legacyPartCost(part, policy, catalog)
			if err != nil {
				return err
			}
			if part.Model == assigned.Model && part.Effort == assigned.Effort {
				continue
			}
			wave[i] = assigned
			s.mu.Lock()
			for j := range s.Plan.Parts {
				if s.Plan.Parts[j].ID == part.ID {
					s.Plan.Parts[j] = assigned
					break
				}
			}
			s.mu.Unlock()
			updated = true
		}
		if updated {
			if err := e.save(ctx, s, ""); err != nil {
				return err
			}
		}
		trees := make([]workspace.Worktree, len(wave))
		for i, part := range wave {
			if err := e.pinPartSkills(ctx, s, part); err != nil {
				return err
			}
			tree := s.Attempts[part.ID]
			member, err := s.member(part.Folder)
			if err != nil {
				return err
			}
			if tree.Path != "" && tree.Project != member.Repository {
				retain(s, tree)
				tree = workspace.Worktree{}
			}
			if tree.Path == "" || (len(s.Members) > 1 && tree.Composite == "") {
				var err error
				tree, err = e.preparePartAttempt(ctx, s, part)
				if err != nil {
					return err
				}
			}
			trees[i] = tree
		}
		results, waveErr := e.runWave(ctx, s, wave, trees, packet)

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.Quarantine != "" {
			return errors.New(s.Quarantine)
		}
		hadUpdate := s.WaveUpdate != nil
		var adopted []partResult
		var resumable []partResult
		var failures error
		for _, result := range results {
			if e.cfg.Skills != nil {
				s.LearningEvidence = append(s.LearningEvidence, result.failures...)
			}
			if s.WaveUpdate.cancels(result.part.ID) {
				if result.steered && result.observedProof && result.err == nil && result.check.Passed && result.check.TreeID == result.commit {
					adopted = append(adopted, result)
					continue
				}
				if result.reusable && s.WaveUpdate.KeepEdits[result.part.ID] {
					resumable = append(resumable, result)
				}
				if err := e.partProgress(ctx, s, result.part, "cancelled", result.attempt, "Cancelled by the accepted revision", result.tree, result.provider, result.model); err != nil {
					failures = errors.Join(failures, err)
				}
				continue
			}
			if result.err != nil {
				if ctx.Err() == nil {
					id := store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, result.part.ID)
					e.workerSettled(ctx, s, id, store.Author{ID: "worker:" + id, Name: result.workerName, Kind: "worker", Provider: result.provider, Model: result.model}, "", false, s.Plan.Revision)

					failures = errors.Join(failures, e.partProgress(ctx, s, result.part, "blocked", result.attempt, result.err.Error(), result.tree, result.provider, result.model))
				}
				failures = errors.Join(failures, partExecutionError(result.part.ID, result.err))
				continue
			}
			if err := e.combine(ctx, s, result, packet); err != nil {
				if s.Advance == nil {
					id := store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, result.part.ID)
					e.workerSettled(ctx, s, id, store.Author{ID: "worker:" + id, Name: result.workerName, Kind: "worker", Provider: result.provider, Model: result.model}, "", false, s.Plan.Revision)
				}
				failures = errors.Join(failures, partExecutionError(result.part.ID, err))
				if s.Advance != nil {
					return failures
				}
			}
		}
		transfers := append(slices.Clone(adopted), resumable...)
		if err := e.finishWaveUpdate(ctx, s, transfers...); err != nil {
			return errors.Join(failures, waveErr, err)
		}
		if err := e.finishRoutedResults(ctx, s, packet); err != nil {
			return errors.Join(failures, waveErr, err)
		}
		if err := errors.Join(failures, waveErr); err != nil {
			return err
		}
		if s.Parked {
			return nil
		}
		if hadUpdate {
			tip, err := e.cfg.Workspaces.InternalTip(ctx, s.Repository)
			if err != nil {
				return err
			}
			packet, err = e.contextPacket(ctx, s, tip)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) runPart(ctx context.Context, s *projectState, part partSpec, tree workspace.Worktree, packet string) (result partResult) {
	result.part, result.tree = part, tree
	ctx = context.WithValue(ctx, workerTargetKey{}, store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID))
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-ctx.Done():
		result.err = ctx.Err()
		return
	}
	actor := partRole(part)
	ctx, clear := e.activity(ctx, actor, actor+" setting up the part", s.ChannelID,
		"thread:"+store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID))
	defer clear()
	if err := e.requireSettledScratch(ctx, s, tree); err != nil {
		result.err = err
		return
	}
	siblingRoots, err := e.partSiblingRoots(ctx, s, part.ID, tree)
	if err != nil {
		result.err = err
		return
	}
	workspaceConfig, warmRoots, err := e.prepareCheckoutWorkspace(ctx, s, tree, true)
	if err != nil {
		result.err = err
		return
	}
	head, err := e.cfg.Workspaces.WorktreeHead(ctx, tree)
	if err != nil {
		result.err = err
		return
	}
	retained := head != tree.Base
	if retained {
		prior := e.recheckRetained(ctx, s, part, tree, head)
		if prior.err != nil {
			return prior
		}
		tree.Base, result.tree.Base = head, head
	}
	policy, err := e.costFor(ctx, s.ProjectID)
	if err != nil {
		result.err = err
		return
	}
	if err := validatePlanCost(&plan{Parts: []partSpec{part}}, policy, e.costCatalog()); err != nil {
		result.err = &mechanicalFailure{phase: "worker cost profile", cause: err}
		return
	}

	model := ""
	if part.Model != nil {
		model = *part.Model
	}
	effort := ""
	role := "worker"
	if part.Effort != nil {
		effort = *part.Effort
	}
	if part.Narrow {
		effort = "low"
		role = "narrow"
	}
	partID := store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID)
	scope := turnScope{ProjectID: s.ProjectID, Image: part.Image, CompositeReadRoots: siblingRoots, UseHomeFolder: workspaceConfig.UseHomeFolder, WarmReadRoots: warmRoots, mcpDirectory: tree.Path, mcpChannels: []string{s.ChannelID, "thread:" + partID}, ReadRoots: []string{filepath.Dir(packet)}, Picks: s.PartSkills[part.ID], Pinned: len(s.PartSkills[part.ID]) > 0, EffortExplicit: part.Effort != nil, OfflineOnly: s.correctMilestoneActive()}
	asker := &consultAsker{projectID: s.ProjectID, partID: part.ID, title: part.Title, partKey: partID, attemptTree: tree.Path}
	if role == "worker" {
		scope.appTools = e.consultTools(s, asker)
	}
	channel, err := e.open(ctx, tree.Path, role, effort, model, true, scope)
	if err != nil {
		result.err = err
		return
	}
	result.provider, result.model = actualChoice(channel, model)
	asker.set(result.provider, result.model)
	actor, err = e.cfg.Store.StartPartWorker(ctx, s.RequesterID, s.ProjectID, partID, result.provider, result.model)
	if err != nil {
		closeChannel(channel)
		result.err = err
		return
	}
	defer e.finishPartWorker(ctx, s, partID)
	defer func() {
		if configured, ok := channel.(*mcpChannel); ok && configured.session != nil {
			if err := configured.closeMCP(); err != nil {
				closeChannel(channel)
				cause := &modelOutcomeError{Outcome: runner.OutcomeQuarantined, Detail: "MCP upstream exit could not be confirmed", cause: err}
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				s.mu.Lock()
				defer s.mu.Unlock()
				s.Quarantine = cause.Error()
				retain(s, tree)
				result.err = errors.Join(cause, e.saveLocked(cleanup, s, ""))
				return
			}
		}
		correction, _ := ctx.Value(waveSteerKey{}).(*waveSteer)
		if correction == nil || result.provider != "claude" {
			closeChannel(channel)
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
		if err := channel.Close(cleanup); err != nil {
			cause := &modelOutcomeError{Outcome: runner.OutcomeQuarantined, Detail: "Claude worker exit could not be confirmed", cause: err}
			s.mu.Lock()
			s.Quarantine = cause.Error()
			retain(s, tree)
			result.err = errors.Join(cause, e.saveLocked(cleanup, s, ""))
			s.mu.Unlock()
			return
		}
		if correction.reuse.Load() && correction.terminal.Load() && e.requireSettledScratch(cleanup, s, tree) == nil {
			result.reusable = true
		}
	}()
	result.workerName = actor
	chatter := &workerChatter{
		engine: e, state: s, part: partID, mode: e.chatterMode(ctx, s.RequesterID),
		author: store.Author{ID: "worker:" + partID, Name: actor, Kind: "worker", Provider: result.provider, Model: result.model},
	}
	ctx = context.WithValue(ctx, chatterKey{}, chatter)
	if source := s.RestartedParts[part.ID]; source != "" {
		ctx = context.WithValue(ctx, restartedWorkerKey{}, restartedWorker{source, partID, actor})
	}

	title := plainChatter(part.Title)
	handoff := actor + ", take the next part."
	if title != "" {
		handoff = actor + ", take “" + title + "”."
	}
	e.sendChatter(ctx, s, partID, fmt.Sprintf("chatter:handoff:%s:%d", partID, s.Plan.Revision), handoff, leadAuthor(s))
	if activity, ok := ctx.Value(activityKey{}).(*activityScope); ok {
		activity.actor = actor
		setActivity(ctx, actor+" setting up the part")
	}
	if part.Prepare != nil {
		_, manifestErr := os.Lstat(filepath.Join(tree.Path, "package.json"))
		// In a new Node project, the worker may need to write package.json first.
		if *part.Prepare != "npm-install" || !errors.Is(manifestErr, os.ErrNotExist) {
			if err := e.prepare(ctx, tree.Path, *part.Prepare, time.Duration(part.Check.Timeout)*time.Second, warmRoots, siblingRoots); err != nil {
				result.err = errors.Join(err, e.requireSettledScratch(context.WithoutCancel(ctx), s, tree))
				return
			}
		}
	}

	input := workerPartInput(packet, tree.Path, part)
	generated := make(map[string][32]byte)
	var generatedPaths []string
	ctx = withGeneratedImages(ctx, &generatedPaths, generated)
	if len(siblingRoots) != 0 {
		input += "\nRead-only sibling checkouts at frozen integration tips:\n" + strings.Join(siblingRoots, "\n")
	}

	if _, restarting := ctx.Value(restartedWorkerKey{}).(restartedWorker); restarting {
		input += "\nInspect any surviving provisional edits. Keep only the work that fits this revised assignment and verify the corrected behavior."
	}
	if retained {
		input += "\nYour retained provisional changes are already present. Inspect them and finish by running the exact check."
	}
	var attemptedReminder bool
	var attemptNumber int
	switched := false
	for attemptNumber < 3 {
		attemptNumber++
		result.attempt = attemptNumber
		e.consults.setAttempt(partID, attemptNumber)
		status := "running"
		if attemptNumber > 1 {
			status = "fixing"
		}
		if err := e.partProgress(ctx, s, part, status, attemptNumber, "", tree, result.provider, result.model); err != nil {
			result.err = err
			return
		}
		setActivity(ctx, actor+" working on the part")
		var report workerReport
		repaired := false
		var reads []string
		proof := &workerCheckProof{workspace: e.cfg.Workspaces, worktree: tree, planned: part.Check, expected: func(command string) bool {
			if correction, ok := ctx.Value(waveSteerKey{}).(*waveSteer); ok {
				if revised := correction.checkCommand(); revised != "" {
					return revised == command
				}
			}
			return part.Check.Command == command
		}}
		proof.reset()
		turnCtx := context.WithValue(ctx, skillReadKey{}, &reads)
		turnInput := input + "\nThe app runs the planned check on your finished work. Report the completed changes without invoking the planned check yourself."
		if !workspaceConfig.ChecksOutsideSandbox {
			turnCtx = context.WithValue(turnCtx, workerProofKey{}, proof)
			checkLine, invocationErr := runner.WorkerCheckInvocation(channel, part.Check.Command)
			if errors.Is(invocationErr, runner.ErrChannelPolicyChanged) && result.provider == "claude" {
				// A Claude process can authorize exactly one immutable script.
				// Reopen before dispatch, after proving the old process has stopped.
				stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
				closeErr := channel.Close(stopCtx)
				if closeErr != nil {
					cause := &modelOutcomeError{Outcome: runner.OutcomeQuarantined, Detail: "Claude worker exit could not be confirmed", cause: closeErr}
					s.mu.Lock()
					s.Quarantine = cause.Error()
					retain(s, tree)
					result.err = errors.Join(cause, e.saveLocked(stopCtx, s, ""))
					s.mu.Unlock()
					cancel()
					return
				}
				cancel()
				if err := e.requireSettledScratch(ctx, s, tree); err != nil {
					result.err = err
					return
				}
				fresh, openErr := e.open(ctx, tree.Path, role, effort, model, true, scope)
				if openErr != nil {
					result.err = openErr
					return
				}
				provider, selectedModel := actualChoice(fresh, model)
				if provider != result.provider || selectedModel != result.model {
					closeChannel(fresh)
					result.err = invocationErr
					return
				}
				channel = fresh
				checkLine, invocationErr = runner.WorkerCheckInvocation(channel, part.Check.Command)
			}
			if invocationErr != nil {
				result.err = invocationErr
				return
			}
			turnInput = input + "\n" + workerCheckInstruction(result.provider, checkLine, part.Check)
		}
		if err := e.askValid(turnCtx, channel, s, "WorkerReport", turnInput, &report, func() error { return validateReport(report) }, &repaired); err != nil {
			var outcome *modelOutcomeError
			provider, _ := runner.ChannelChoice(channel)
			canSwitch := provider != "" && role == "worker" && !part.Image && !switched && attemptNumber < 3 &&
				errors.As(err, &outcome) && outcome.Outcome == runner.OutcomeLimited
			if !canSwitch {
				result.err = err
				return
			}
			if scratchErr := e.requireSettledScratch(ctx, s, tree); scratchErr != nil {
				result.err = scratchErr
				return
			}
			if configured, ok := channel.(*mcpChannel); ok && configured.session != nil {
				if err := configured.closeMCP(); err != nil {
					result.err = err
					return
				}
			}
			retry := scope
			retry.AvoidProvider = provider
			alternate, openErr := e.open(ctx, tree.Path, role, effort, model, true, retry)
			if openErr != nil {
				result.err = err
				return
			}
			nextProvider, nextModel := runner.ChannelChoice(alternate)
			if nextProvider == "" || nextProvider == provider {
				closeChannel(alternate)
				result.err = err
				return
			}
			closeChannel(channel)
			channel = alternate
			result.provider, result.model = nextProvider, nextModel
			chatter.author.Provider, chatter.author.Model = nextProvider, nextModel
			asker.set(nextProvider, nextModel)
			switched = true
			input += "\nA previous provider stopped at its usage limit. Inspect existing worktree changes and complete the same assigned request; preserve work that already satisfies it."
			continue
		}
		if err := e.requireSettledScratch(ctx, s, tree); err != nil {
			result.err = err
			return
		}
		if correction, ok := ctx.Value(waveSteerKey{}).(*waveSteer); ok {
			replacement, summary, acknowledged := correction.corrected(report.Summary)
			if acknowledged {
				if replacement == nil || repaired || attemptNumber != 1 || report.Status != "done" || report.Prepare != nil {
					result.err = errors.New("worker did not verify completion of the accepted live correction")
					return
				}
				part, report.Summary = *replacement, summary
				result.part, result.steered = part, true
			}
		}
		result.summary = report.Summary
		if chatter.muted.Load() {
			result.summary = ""
		}
		if err := e.partReport(ctx, s, part, attemptNumber, result.summary, result.provider, result.model); err != nil {
			result.err = err
			return
		}
		switch report.Status {
		case "blocked":
			if chatter.muted.Load() {
				result.err = errors.New("the worker reported a blocker")
			} else {
				result.err = errors.New(report.Blocker.Detail)
			}
			if !workspaceConfig.ChecksOutsideSandbox {
				treeID, failed := proof.result(ctx, part.Check)
				failed.TreeID = treeID
				result.err = errors.Join(result.err, sandboxDenial(failed))
			}
			return
		case "needs_prepare":
			if err := e.prepare(ctx, tree.Path, *report.Prepare, time.Duration(part.Check.Timeout)*time.Second, warmRoots, siblingRoots); err != nil {
				result.err = err
				return
			}
			part.Prepare = report.Prepare
			result.part = part
			input = "The approved dependency recipe completed. Finish the part and report."
			continue
		}
		if report.Prepare != nil {
			part.Prepare = report.Prepare
			result.part = part
		}
		if part.Prepare != nil && *part.Prepare == "npm-install" {
			// Capture the approved lockfile before checking the frozen commit.
			if err := e.prepare(ctx, tree.Path, *part.Prepare, time.Duration(part.Check.Timeout)*time.Second, warmRoots, siblingRoots); err != nil {
				result.err = errors.Join(err, e.requireSettledScratch(context.WithoutCancel(ctx), s, tree))
				return
			}
		}
		if err := e.verifyPartSiblings(ctx, s, part.ID, tree); err != nil {
			result.err = err
			return
		}
		paths, err := e.cfg.Workspaces.ChangedPaths(ctx, tree)
		if err != nil {
			result.err = err
			return
		}
		if len(paths) == 0 && !retained {
			result.err = errors.New("worker produced no changed project files")
			return
		}
		if s.correctMilestoneActive() && hasProjectInstructionEdits(paths) {
			result.err = errors.New("the correct skill must report instruction changes in chat, not edit instruction files")
			return
		}
		var exactTree string
		var checked checks.Result
		if workspaceConfig.ChecksOutsideSandbox {
			if result.steered {
				result.err = errors.New("the revised work must return through the saved plan before an app-run check")
				return
			}
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
			closeErr := channel.Close(stopCtx)
			if closeErr != nil {
				cause := &modelOutcomeError{Outcome: runner.OutcomeQuarantined, Detail: "worker exit could not be confirmed before app check", cause: closeErr}
				s.mu.Lock()
				s.Quarantine = cause.Error()
				retain(s, tree)
				result.err = errors.Join(cause, e.saveLocked(stopCtx, s, ""))
				s.mu.Unlock()
				cancel()
				return
			}
			cancel()
			if err := e.requireSettledScratch(ctx, s, tree); err != nil {
				result.err = err
				return
			}
			var folders []workspace.WarmFolder
			for _, folder := range workspaceConfig.WarmFolders {
				folders = append(folders, workspace.WarmFolder{Path: folder.Path, Mode: "copy"})
			}
			exactTree, checked, err = e.runWorkerHostCheck(ctx, s, part, tree, attemptNumber, folders)
			if err != nil {
				result.err = err
				return
			}
		} else {
			exactTree, checked = proof.result(ctx, part.Check)
		}
		if exactTree == "" {
			if attemptedReminder || result.steered || attemptNumber == 3 {
				result.err = errors.New("the worker did not run the exact check after its last changes")
				return
			}
			attemptedReminder = true
			input = "The app did not observe a qualifying check after the last file change. Run the exact check below and report its result."
			continue
		}
		checked.TreeID = exactTree
		output := checked.Stdout
		if chatter.muted.Load() {
			checked.Stdout = ""
		}
		if !checked.Passed {
			if e.cfg.Skills != nil {
				result.failures = append(result.failures, learningFailure{
					Part: part.ID, Attempt: attemptNumber, Command: checked.Command,
					Behavioral: true, Stdout: learningTail(checked.Stdout),
				})
			}
			if err := e.partCheck(ctx, s, part, "part", checked, ""); err != nil {
				result.err = err
				return
			}
			if result.steered || attemptNumber == 3 {
				result.err = checkFailure(checked)
				if !workspaceConfig.ChecksOutsideSandbox {
					result.err = errors.Join(result.err, e.noteWorkspaceCheckFailure(ctx, s, part.ID, checked))
				}
				return
			}
			if checked.ExitCode == nil {
				result.err = checkFailure(checked)
				return
			}
			if workspaceConfig.ChecksOutsideSandbox {
				fresh, openErr := e.open(ctx, tree.Path, role, effort, model, true, scope)
				if openErr != nil {
					result.err = openErr
					return
				}
				provider, selectedModel := actualChoice(fresh, model)
				if provider != result.provider || selectedModel != result.model {
					closeChannel(fresh)
					result.err = errors.New("worker assignment changed while repairing an app-run check")
					return
				}
				channel = fresh
				input = workerPartInput(packet, tree.Path, part) + fmt.Sprintf("\nThe app's check exited with status %d. Fix the root cause and report again. Output:\n%s", *checked.ExitCode, learningTail(output+"\n"+checked.Stderr))
				continue
			}
			input = fmt.Sprintf("Your check exited with status %d. Fix the root cause and run it again after your last edit. Output:\n%s",
				*checked.ExitCode, output)
			continue
		}
		if configured, ok := channel.(*mcpChannel); !workspaceConfig.ChecksOutsideSandbox && ok && configured.session != nil {
			if err := configured.closeMCP(); err != nil {
				result.err = err
				return
			}
			if settledTree, _ := proof.result(ctx, part.Check); settledTree != exactTree {
				result.err = errors.New("MCP changed the worktree after its last verified check")
				return
			}
			paths, err = e.cfg.Workspaces.ChangedPaths(ctx, tree)
			if err != nil {
				result.err = err
				return
			}
			if s.correctMilestoneActive() && hasProjectInstructionEdits(paths) {
				result.err = errors.New("the correct skill must report instruction changes in chat, not edit instruction files")
				return
			}
			if len(paths) == 0 && !retained {
				result.err = errors.New("worker produced no changed project files")
				return
			}
		}
		images, err := verifyProjectImages(ctx, tree, part.Image, paths, report.Attachments, generated)
		if err != nil {
			result.err = err
			return
		}
		if len(paths) == 0 {
			result.commit = head
		} else {
			result.commit, err = e.cfg.Workspaces.CaptureCheckedTree(ctx, tree, paths, "Part "+part.ID+": "+part.Title, exactTree)
			if err != nil {
				result.err = err
				return
			}
		}
		checked.TreeID = result.commit
		result.check, result.observedProof = checked, true
		if e.cfg.Skills != nil {
			e.recordSkillOutcome(ctx, s, result, reads)
		}
		if err := e.partCheck(ctx, s, part, "part", checked, ""); err != nil {
			result.err = err
			return
		}
		if len(images) != 0 {
			if err := e.cfg.Store.SendPartMessage(ctx, s.RequesterID, store.PartMessageInput{
				ProjectID: s.ProjectID, PartID: partID,
				ClientID: fmt.Sprintf("images:%d:%d", s.Plan.Revision, attemptNumber),
				Text:     "Images from the checked part.", Author: chatter.author, Images: images,
			}); err != nil {
				result.err = err
				return
			}
		}
		result.firstCleanPass = !workspaceConfig.ChecksOutsideSandbox && !result.steered && attemptNumber == 1 && part.Prepare == nil &&
			!repaired && !chatter.steered.Load()
		return
	}
	result.err = errors.New("worker used all execution tries")
	return
}

func (e *Engine) requireSettledScratch(ctx context.Context, s *projectState, tree workspace.Worktree) error {
	verify, cancelVerify := context.WithTimeout(ctx, 5*time.Second)
	defer cancelVerify()
	found, err := e.cfg.Workspaces.HasRuntimeScratch(verify, tree)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	cause := &modelOutcomeError{Outcome: runner.OutcomeQuarantined, Detail: "attempt contains unreaped provider or check scratch"}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Quarantine = cause.Error()
	s.Parked = true
	retain(s, tree)
	return errors.Join(cause, e.saveLocked(persist, s, ""))
}

func retain(s *projectState, tree workspace.Worktree) {
	for _, prior := range s.Retained {
		if prior.Path == tree.Path {
			return
		}
	}
	s.Retained = append(s.Retained, tree)
}

func (e *Engine) combine(ctx context.Context, s *projectState, r partResult, packet string) error {
	ctx, clear := e.activity(ctx, "App", "App integrating checked work", s.ChannelID,
		"thread:"+store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, r.part.ID))
	defer clear()
	if !r.observedProof || !successfulNarrowCheck(r.check, r.commit, r.part.Check.Command) {
		return errors.New("integration requires the worker's verified check receipt")
	}
	commit := r.commit
	// A repaired worker may have more than one provisional commit; combine the
	// net changes since the recorded original worker base.
	original := s.Attempts[r.part.ID].Base
	if r.tree.Base != original {
		var err error
		commit, err = e.cfg.Workspaces.Squash(ctx, r.tree, original, r.commit, "Part "+r.part.ID+": "+r.part.Title)
		if err != nil {
			return err
		}
	}
	integration, err := e.cfg.Workspaces.Combine(ctx, r.tree.Project, commit)
	conflicted := errors.Is(err, workspace.ErrConflict)
	if conflicted {
		retain(s, integration.Worktree)
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
		repairModel, repairEffort := "", ""
		if r.provider != "" && r.model != "" {
			repairModel = r.provider + ":" + r.model
		}
		if r.part.Effort != nil {
			repairEffort = *r.part.Effort
			if r.part.Model != nil && repairModel != *r.part.Model {
				// Worker failover uses the fallback model at low effort.
				repairEffort = "low"
			}
		}
		channel, openErr := e.open(ctx, integration.Worktree.Path, "conflict", repairEffort, repairModel, true, turnScope{ProjectID: s.ProjectID, ReadRoots: []string{filepath.Dir(packet)}, Picks: s.PartSkills[r.part.ID], EffortExplicit: repairEffort != "", Narrow: r.part.Narrow, OfflineOnly: s.correctMilestoneActive()})
		if openErr != nil {
			return openErr
		}
		partID := store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, r.part.ID)
		provider, model := actualChoice(channel, "")
		if _, presenceErr := e.cfg.Store.StartPartWorker(ctx, s.RequesterID, s.ProjectID, partID, provider, model); presenceErr != nil {
			closeChannel(channel)
			return presenceErr
		}
		var report workerReport
		prompt := "Resolve the conflicts in " + strings.Join(integration.Conflicts, ", ") + " while preserving both parts. Do not run Git. Context: " + packet
		askErr := e.askValid(ctx, channel, s, "WorkerReport", prompt, &report, func() error {
			if report.Status != "done" {
				return errors.New("a successful conflict resolution is required")
			}
			return validateReport(report)
		})
		closeChannel(channel)
		e.finishPartWorker(ctx, s, partID)
		if askErr != nil {
			return askErr
		}
		if err := e.requireSettledScratch(ctx, s, integration.Worktree); err != nil {
			return err
		}
		if s.correctMilestoneActive() {
			paths, err := e.cfg.Workspaces.ChangedPaths(ctx, integration.Worktree)
			if err != nil {
				return err
			}
			if hasProjectInstructionEdits(paths) {
				return errors.New("the correct skill must report instruction changes in chat, not edit instruction files")
			}
		}
		integration, err = e.cfg.Workspaces.Resolve(ctx, integration, "Resolve "+r.part.ID)
	}
	if err != nil {
		return err
	}

	if len(s.Plan.Parts) == 1 {
		workerTree, err := e.cfg.Workspaces.CommitTree(ctx, r.tree.Project, r.commit)
		if err != nil {
			return err
		}
		integratedTree, err := e.cfg.Workspaces.CommitTree(ctx, r.tree.Project, integration.Commit)
		if err != nil {
			return err
		}
		if integratedTree != workerTree {
			return errors.New("single-part integration changed the worker's checked tree")
		}
	}
	s.Advance = &partReceipt{ID: r.part.ID, Summary: r.summary, Provider: r.provider, Model: r.model, WorkerName: r.workerName,
		Attempt: r.tree, AttemptHead: r.commit, AttemptNumber: r.attempt, Integration: integration, Check: r.check, WorkerObservedProof: true}
	if composite, ok := s.ActiveComposites[r.part.ID]; ok && composite.Root == r.tree.Composite {
		s.Advance.Inputs = slices.Clone(composite.Members)
	}
	if r.firstCleanPass && !conflicted && r.part.Narrow {
		s.Advance.NarrowWorkerCheck = &r.check
	}
	for i, tree := range s.Retained {
		if tree.Path == integration.Worktree.Path {
			s.Retained = append(s.Retained[:i], s.Retained[i+1:]...)
			break
		}
	}
	if err := e.save(ctx, s, ""); err != nil {
		return err
	}
	return e.finishPart(ctx, s)
}

func (e *Engine) finishPart(ctx context.Context, s *projectState) error {
	item := s.Advance
	ignored, err := e.cfg.Workspaces.HasIgnoredOutputs(ctx, item.Attempt)
	if err != nil {
		return err
	}
	if err := e.cfg.Workspaces.Advance(ctx, item.Integration.Worktree.Project, item.Integration.Worktree.Base, item.Integration.Commit); err != nil {
		return err
	}
	for _, part := range s.Plan.Parts {
		if part.ID != item.ID {
			continue
		}

		if err := e.partProgress(ctx, s, part, "merged", item.AttemptNumber, item.Summary, workspace.Worktree{}, item.Provider, item.Model); err != nil {
			return err
		}
		id := store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID)
		e.workerSettled(ctx, s, id, store.Author{ID: "worker:" + id, Name: item.WorkerName, Kind: "worker", Provider: item.Provider, Model: item.Model}, item.Summary, true, s.Plan.Revision)
		break
	}
	s.Completed[item.ID] = *item
	if s.Narrow != nil && s.Narrow.PartID == item.ID {
		s.Narrow = nil
	}
	delete(s.Attempts, item.ID)
	s.Advance = nil

	if composite, ok := s.ActiveComposites[item.ID]; ok && composite.Root == item.Attempt.Composite {
		for i, member := range composite.Members {
			if member.Path == item.Attempt.Path {
				composite.Members[i] = settled(item.Attempt, item.AttemptHead)
			}
		}
		if ignored {
			retain(s, item.Attempt)
			delete(s.ActiveComposites, item.ID)
			s.RetainedComposites = append(s.RetainedComposites, composite)
		} else {
			delete(s.ActiveComposites, item.ID)
			s.CompositeCleanup = append(s.CompositeCleanup, composite)
		}
	} else if ignored {
		retain(s, item.Attempt)
	} else {
		s.Cleanup = append(s.Cleanup, settled(item.Attempt, item.AttemptHead))
	}
	s.Cleanup = append(s.Cleanup, settled(item.Integration.Worktree, item.Integration.Commit))
	if err := e.save(ctx, s, ""); err != nil {
		return err
	}
	return e.flushCleanup(ctx, s)
}

func (e *Engine) recipes(s *projectState, extra *string) []*string {
	result := []*string{}
	for _, part := range s.Plan.Parts {
		if _, ok := s.Completed[part.ID]; ok && part.Prepare != nil {
			result = append(result, part.Prepare)
		}
	}
	if extra != nil {
		result = append(result, extra)
	}
	return result
}

func (e *Engine) checkExact(ctx context.Context, s *projectState, commit string, spec checkSpec, recipes []*string) (checks.Result, error) {
	if superficialCheck(spec.Command) {
		return checks.Result{}, &mechanicalFailure{phase: "check", cause: errors.New("replace the source-text or file-existence check with a behavioral assertion")}
	}
	if scope, ok := ctx.Value(activityKey{}).(*activityScope); ok {
		scope.update("App running a check")
		defer scope.update(scope.base)
	} else {
		var clear func()
		ctx, clear = e.activity(ctx, "App", "App running a check", s.ChannelID)
		defer clear()
	}
	if err := e.admitWork(s.Repository.Folder); err != nil {
		return checks.Result{}, err
	}
	tree, err := e.cfg.Workspaces.Prepare(ctx, s.Repository, commit)
	if err != nil {
		return checks.Result{}, err
	}
	workspaceConfig, warmRoots, err := e.prepareCheckoutWorkspace(ctx, s, tree, false)
	if err != nil {
		return checks.Result{}, errors.Join(err, e.cleanupChecked(ctx, s, tree, false))
	}
	chain := toolchain(tree.Path, spec.Command)
	timeout := time.Duration(spec.Timeout) * time.Second
	seen := map[string]bool{}
	for _, recipe := range recipes {
		if recipe == nil {
			continue
		}
		checkRecipe := *recipe
		if checkRecipe == "npm-install" {
			checkRecipe = "npm-ci"
		}
		if seen[checkRecipe] {
			continue
		}
		seen[checkRecipe] = true
		if err := e.prepare(ctx, tree.Path, checkRecipe, timeout, warmRoots); err != nil {
			if hold := e.requireSettledScratch(context.WithoutCancel(ctx), s, tree); hold != nil {
				return checks.Result{}, errors.Join(err, hold)
			}
			return checks.Result{}, errors.Join(err, e.cleanupChecked(ctx, s, tree, false))
		}
	}
	result, err := e.cfg.Checks.Run(ctx, checks.Request{Worktree: tree.Path, TreeID: commit, Command: spec.Command, Toolchain: chain, Timeout: timeout, AllowNetwork: true, UseHomeFolder: workspaceConfig.UseHomeFolder, WarmReadRoots: warmRoots})
	if errors.Is(err, checks.ErrDependencyPreparation) {
		err = &mechanicalFailure{phase: "dependency preparation", cause: err}
	}
	if hold := e.requireSettledScratch(context.WithoutCancel(ctx), s, tree); hold != nil {
		return result, errors.Join(err, hold)
	}
	return result, errors.Join(err, e.cleanupChecked(ctx, s, tree, err == nil && result.Passed))
}

func (e *Engine) prepare(ctx context.Context, path, recipe string, timeout time.Duration, roots ...[]string) error {
	if err := e.admitWork(path); err != nil {
		return err
	}
	request := checks.PrepareRequest{Worktree: path, Recipe: recipe, Timeout: timeout}
	if len(roots) > 0 {
		request.WarmReadRoots = roots[0]
	}
	if len(roots) > 1 {
		request.CompositeReadRoots = roots[1]
	}
	result, err := e.cfg.Checks.Prepare(ctx, request)
	if err != nil {
		return &mechanicalFailure{phase: "preparation " + recipe, cause: err}
	}
	if !result.Passed {
		return &mechanicalFailure{phase: "preparation " + recipe, cause: checkFailure(result)}
	}
	return nil
}

func (e *Engine) prepareCheckoutWorkspace(ctx context.Context, s *projectState, tree workspace.Worktree, worker bool) (store.ProjectWorkspace, []string, error) {
	config, err := e.cfg.Store.ProjectWorkspace(ctx, s.RequesterID, s.ProjectID)
	if err != nil {
		return config, nil, err
	}
	// Warm selections are relative to the primary project folder.
	if tree.Project.CommonDir != s.Repository.CommonDir {
		config.WarmFolders = nil
	}
	folders := make([]workspace.WarmFolder, 0, len(config.WarmFolders))
	for _, folder := range config.WarmFolders {
		folders = append(folders, workspace.WarmFolder{Path: folder.Path, Mode: folder.Mode})
	}
	linksVerified := warmLinksVerified(e.cfg.Checks)
	if worker {
		linksVerified = linksVerified && warmLinksVerified(e.cfg.Runner)
	}
	roots, err := e.cfg.Workspaces.PrepareWarmInputs(ctx, tree, folders, linksVerified)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		err = &mechanicalFailure{phase: "warm folder setup", cause: err}
	}
	return config, roots, err
}

func warmLinksVerified(runtime any) bool {
	capability, ok := runtime.(interface{ WarmLinksVerified() bool })
	return ok && capability.WarmLinksVerified()
}

func toolchain(folder, command string) checks.Toolchain {
	// Check commands often collect test output with a POSIX substitution,
	// where "go" is attached to "$(" rather than separated by whitespace.
	words := strings.FieldsFunc(command, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("();|&", r)
	})
	for _, word := range words {
		switch filepath.Base(word) {
		case "go":
			return checks.ToolchainGo
		case "node", "npm", "npx":
			return checks.ToolchainNode
		}
	}
	if _, err := os.Stat(filepath.Join(folder, "go.mod")); err == nil {
		return checks.ToolchainGo
	}
	return checks.ToolchainNode
}

func checkFailure(result checks.Result) error {
	return &mechanicalFailure{phase: "check", cause: errors.Join(fmt.Errorf("%q failed: %s", result.Command, strings.TrimSpace(result.Stdout+"\n"+result.Stderr)), sandboxDenial(result))}
}
