package project

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

type partResult struct {
	part            partSpec
	tree            workspace.Worktree
	commit, summary string
	provider, model string
	workerName      string
	check           checks.Result
	review          string // what came of the Reviewer's look
	err             error
	failures        []learningFailure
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

// building reports whether the milestone has begun and some of its parts can
// run now.
func (s *projectState) building() bool {
	return s.BranchMode != nil && s.BranchMode.Number == s.Plan.Milestone.Number && s.Delivery == nil &&
		slices.ContainsFunc(readyParts(s.Plan, s.Completed), func(part partSpec) bool { return !slices.Contains(s.held, part.ID) })
}

// subject is the message of the part's commit.
func (p partSpec) subject() string { return "Part " + p.ID + ": " + p.Title }

// reopen makes a part of p count as not done, and with it every part that
// built on it.
func (s *projectState) reopen(p plan, id string) {
	receipt, done := s.Completed[id]
	if !done {
		return
	}
	delete(s.Completed, id)
	s.left = append(s.left, receipt)
	for _, part := range p.Parts {
		if slices.Contains(part.Dependencies, id) {
			s.reopen(p, part.ID)
		}
	}
}

// prepareWavePart gives a part its folder, and reports whether it is the one
// an earlier worker of the part left.
func (e *Engine) prepareWavePart(ctx context.Context, s *projectState, part partSpec) (tree workspace.Worktree, resumed bool, err error) {
	member, err := s.member(part.Folder)
	if err != nil {
		return workspace.Worktree{}, false, err
	}
	s.mu.Lock()
	tree = s.Attempts[part.ID]
	s.mu.Unlock()
	// A part that moved to another folder starts again.
	if tree.Path == "" || !tree.Project.Equal(member.Repository) || len(tree.Siblings) != len(s.Members)-1 {
		old := tree
		if tree, err = e.preparePartAttempt(ctx, s, part); err == nil {
			e.dropCopy(ctx, s, old)
		}
		return tree, false, err
	}
	return tree, true, e.cfg.Workspaces.UndoCheck(ctx, tree)
}

// runPart runs the part's worker in its folder. resumed says that a worker
// was there before, whose work is still in it.
func (e *Engine) runPart(ctx context.Context, s *projectState, part partSpec, tree workspace.Worktree, resumed bool, packet string) (result partResult) {
	result.part, result.tree = part, tree
	if err := e.partAccess(ctx, s, part); err != nil {
		result.err = err
		return
	}
	if err := e.installPrograms(ctx, s, part); err != nil {
		result.err = err
		return
	}
	partID := s.partID(part.ID)
	member := workerID(partID)
	actor := "Worker"
	ctx, clear := e.activity(ctx, actor, actor+" is setting up the part", s.ChannelID, "thread:"+partID)
	defer clear()
	siblingRoots := siblingRoots(tree)
	workspaceConfig, err := e.prepareCheckoutWorkspace(ctx, s, tree, part.SeedFolders...)
	if err != nil {
		result.err = err
		return
	}
	model, effort, role := "", "", "worker"
	if part.Model != nil && part.Effort != nil {
		model, effort = *part.Model, *part.Effort
	}
	if part.Narrow {
		model, effort, role = "", "low", "narrow"
	}
	s.mu.Lock()
	limited := s.limited[part.ID]
	s.mu.Unlock()
	picks, _ := e.cfg.Skills.Pick(part.Skills)
	scope := turnScope{ProjectID: s.ProjectID, Image: part.Image, KeepSession: true, CompositeReadRoots: siblingRoots, GitData: tree.GitData(), UseHomeFolder: workspaceConfig.UseHomeFolder, mcpDirectory: tree.Path, ReadRoots: []string{filepath.Dir(packet)}, Picks: picks}
	checkTool, err := e.workerCheckTool(s, part, tree)
	if err != nil {
		result.err = err
		return
	}
	scope.Cache = checkTool.request.Cache
	scope.AllowOutsideWorkerCommands = workspaceConfig.ChecksOutsideSandbox && normalWorkerAccess(role, true, scope)
	scope.appTools = append(e.chatTools(s.ProjectID, member), checkTool.tool(), checkTool.updateTool(s), e.historyTool(s))
	if scope.AllowOutsideWorkerCommands {
		scope.appTools = append(scope.appTools, checkTool.hostCommandTool())
	}
	if !part.Image && e.canDraw(ctx, s.ProjectID) {
		scope.appTools = append(scope.appTools, e.pictureTool(s.ProjectID))
	}
	if limited != nil {
		scope.AvoidProvider = limited.Provider
	}
	channel, err := e.open(ctx, tree.Path, role, effort, model, true, scope)
	if err != nil {
		result.err = err
		if limited != nil {
			result.err = errors.Join(limited, err) // no other provider: the usage limit waits
		}
		return
	}
	result.provider, result.model, effort = actualChoice(channel, model)
	worker, err := e.cfg.Store.SetPartWorker(ctx, s.ProjectID, partID, true, result.provider, result.model, effort)
	if err != nil {
		closeChannel(channel)
		result.err = err
		return
	}
	actor = worker.Name
	defer e.finishPartWorker(ctx, s, partID)
	defer func() {
		if configured, ok := channel.(*mcpChannel); ok && configured.session != nil {
			if err := configured.closeMCP(); err != nil {
				closeChannel(channel)
				result.err = &modelOutcomeError{Outcome: runner.OutcomeFailed, Detail: "MCP upstream exit could not be confirmed", cause: err}
				return
			}
		}
		closeChannel(channel)
	}()
	result.workerName = actor
	author := store.Author{ID: member, Name: actor, Kind: "worker", Provider: result.provider, Model: result.model}
	setActor(ctx, actor, "is setting up the part")
	if resumed {
		if err := e.finishedBefore(ctx, s, &result, checkTool); err != nil {
			result.err = err
			return
		}
	}
	if err := e.partProgress(ctx, s, part, "running", "", tree, result.provider, result.model); err != nil {
		result.err = err
		return
	}
	var report workerReport
	turnCtx := context.WithValue(context.WithValue(ctx, seatKey{}, &seat{member: member, name: actor, channelID: s.ChannelID, commands: &checkTool.commands}), workerRunCheckKey{}, checkTool)
	briefed := false
	// turn has the worker work until its check passes. Its message is for the
	// customer, or for the member it answers.
	turn := func(input, to string) error {
		defer func() { result.tree = checkTool.tree }() // it may have been brought up to date
		setActor(ctx, actor, "is working on the part")
		if !briefed {
			chat, err := e.workerChat(ctx, s.ProjectID, member)
			if err != nil {
				return err
			}
			brief := workerPartInput(packet, tree.Path, s.needs(part), part) + workerSubmoduleContext(tree, part) + "\n" + chat
			if len(siblingRoots) != 0 {
				brief += "\nRead-only sibling checkouts at frozen integration tips:\n" + strings.Join(siblingRoots, "\n")
			}
			if resumed {
				brief += "\nThis part was worked on before, and that work is still in this folder. If you remember doing it, go on where you were: what ran then has ended, and your $TMPDIR is empty. If not, look at it first. Keep what fits the assignment. The customer knows that the work goes on, so don't write that you're back."
			}
			input, briefed = strings.TrimSpace(brief+part.waited+"\n"+input), true
		}
		rules, err := e.rulesText(ctx, s.ProjectID, false) // they may have changed since its last turn
		if err != nil {
			return err
		}
		input += rules + "\nAfter your final edit, call the project tool run_check with no arguments and wait for its result. Do not separately run the planned check in a shell. Only report completion after the tool confirms success."
		if err := e.askValid(turnCtx, channel, s, "WorkerReport", input, &report, func() error { return validateReport(report) }); err != nil {
			return err
		}
		result.summary = strings.TrimSpace(result.summary + "\n" + report.Summary)
		if err := e.partReport(ctx, s, partID, report.runID, report.Summary, author); err != nil {
			return err
		}
		if report.Status == "blocked" {
			e.sayReport(ctx, s, member, "", report)
			err := fmt.Errorf("%w: %s", errBlocked, report.Blocker.Detail)
			if report.Blocker.Access != "" && normalWorkerAccess(role, true, scope) {
				err = errors.Join(err, &accessNeed{access: report.Blocker.Access, what: report.Blocker.What})
			}
			return err
		}
		// The worker's own run_check result for these exact files is the proof.
		checked, err := checkTool.result(ctx)
		if err != nil {
			return err
		}
		if err := e.cfg.Store.RecordPartCheck(ctx, store.PartCheckInput{ProjectID: s.ProjectID, PartID: partID, Check: *checkSummary(checked)}); err != nil {
			return err
		}
		if !checked.Passed {
			// The worker was told to report only after its check passed; the
			// Lead decides what happens to a part reported with a failing check.
			result.failures = append(result.failures, learningFailure{Part: part.ID, Command: checked.Command, Stdout: learningTail(checked.Stdout)})
			return checkFailure(checked)
		}
		result.commit, result.check = checked.TreeID, checked
		e.sayReport(ctx, s, member, to, report)
		return nil
	}
	if result.commit == "" {
		if result.err = turn("", ""); result.err != nil {
			return
		}
	}
	result.err = e.reviewPart(ctx, s, &result, packet, scope, func(input string) error { return turn(input, reviewerID(s.ProjectID)) })
	return
}

// finishedBefore takes up a part whose worker had finished when the work was
// stopped: its last check passed on the files as they are, and nobody has
// written to the worker since. Only the Reviewer's look is missing.
func (e *Engine) finishedBefore(ctx context.Context, s *projectState, r *partResult, tool *workerCheckTool) error {
	report, check, err := e.cfg.Store.PartReport(ctx, s.ProjectID, s.partID(r.part.ID))
	if err != nil || !check.Passed || check.Command != r.part.Check.Command {
		return err
	}
	commit, err := e.cfg.Workspaces.Commit(ctx, r.tree, r.part.subject())
	if err != nil || commit != check.TreeID {
		return err
	}
	tool.last = checks.Result{TreeID: commit, Command: check.Command, Passed: true, ExitCode: check.ExitCode, Stdout: check.OutputTail}
	r.summary, r.commit, r.check = report, commit, tool.last
	return nil
}

// switchProvider runs a part again after its worker hit a usage limit, when
// the operator's switch setting is on. The next attempt avoids the limited
// provider, and Resolve picks another. A second limit waits for the reset.
func (e *Engine) switchProvider(ctx context.Context, s *projectState, r partResult) bool {
	var outcome *modelOutcomeError
	if !errors.As(r.err, &outcome) || outcome.Outcome != runner.OutcomeLimited || outcome.Provider == "" ||
		r.part.Image || s.limited[r.part.ID] != nil {
		return false
	}
	settings, err := e.cfg.Store.Settings(ctx)
	if err != nil || !settings.SwitchWorkersOnLimit {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limited == nil {
		s.limited = make(map[string]*modelOutcomeError)
	}
	s.limited[r.part.ID] = outcome
	return true
}

func (e *Engine) combine(ctx context.Context, s *projectState, r partResult, packet string) error {
	partID := s.partID(r.part.ID)
	ctx, clear := e.activity(ctx, "App", "The app is adding the finished part to the project", s.ChannelID, "thread:"+partID)
	defer clear()
	receipt := partReceipt{ID: r.part.ID, Summary: r.summary, Provider: r.provider, Model: r.model, WorkerName: r.workerName,
		Attempt: r.tree, Check: r.check, Review: r.review}
	tip, err := e.cfg.Workspaces.InternalTip(ctx, r.tree.Project)
	if err != nil {
		return err
	}
	integration, err := e.cfg.Workspaces.Combine(ctx, r.tree.Project, tip, r.tree.Base, r.commit, r.part.subject())
	if conflict := (*workspace.ConflictError)(nil); errors.As(err, &conflict) {
		integration, err = e.cfg.Workspaces.PrepareConflict(ctx, r.tree.Project, conflict)
		defer e.dropCopy(ctx, s, integration.Worktree)
		if err != nil {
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
		picks, _ := e.cfg.Skills.Pick(r.part.Skills)
		channel, openErr := e.open(ctx, integration.Worktree.Path, "conflict", repairEffort, repairModel, true, turnScope{ProjectID: s.ProjectID, GitData: integration.Worktree.GitData(), ReadRoots: []string{filepath.Dir(packet)}, Picks: picks, Narrow: r.part.Narrow})
		if openErr != nil {
			return openErr
		}
		provider, model, effort := actualChoice(channel, "")
		if _, presenceErr := e.cfg.Store.SetPartWorker(ctx, s.ProjectID, partID, true, provider, model, effort); presenceErr != nil {
			closeChannel(channel)
			return presenceErr
		}
		integration, err = e.resolveConflicts(ctx, s, channel, integration, "Preserve both parts. Context: "+packet, r.part.subject())
		e.finishPartWorker(ctx, s, partID)
	}
	if err != nil {
		return err
	}
	if integration.Commit == tip {
		// A part that changed nothing, such as one that only tests the others,
		// is finished once its check passed. It has no commit to combine.
		integration = workspace.Integration{Worktree: workspace.Worktree{Project: r.tree.Project}}
	}
	receipt.Integration = integration
	if receipt.Files, err = e.giveFiles(ctx, s, r); err != nil {
		return err
	}
	return e.finishPart(ctx, s, receipt)
}

// giveFiles brings the files that a finished part gives the customer, such as
// a packed game, into their project folder and tells them where they are.
func (e *Engine) giveFiles(ctx context.Context, s *projectState, r partResult) ([]string, error) {
	handed, err := e.cfg.Workspaces.HandOver(ctx, r.tree, r.part.Title)
	if err != nil || handed.Folder == "" {
		return nil, err
	}
	_, err = e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: s.ChannelID, Folder: handed.Folder,
		Text: fmt.Sprintf("Finished and in your project folder, under **%s**: %s", workspace.FinishedFolder, strings.Join(handed.Names, ", ")), Detail: handed.Folder})
	return handed.Names, err
}

// resolveConflicts has the worker on channel resolve the folder's merge
// conflicts, closes the channel and commits the result.
func (e *Engine) resolveConflicts(ctx context.Context, s *projectState, channel runner.Channel, integration workspace.Integration, prompt, subject string) (workspace.Integration, error) {
	var report workerReport
	rules, err := e.rulesText(ctx, s.ProjectID, false)
	if err != nil {
		closeChannel(channel)
		return integration, err
	}
	prompt = "Resolve the merge conflicts in " + strings.Join(integration.Conflicts, ", ") + ". The app commits the resolution. " + prompt + "\n" + rules
	err = e.askValid(ctx, channel, s, "WorkerReport", prompt, &report, func() error {
		if report.Status != "done" {
			return errors.New("a successful conflict resolution is required")
		}
		return validateReport(report)
	})
	closeChannel(channel)
	if err != nil {
		return integration, err
	}
	return e.cfg.Workspaces.Resolve(ctx, integration, subject)
}

// finishPart saves the combined part, then moves the folder's private
// integration ref to it with Git's compare-and-swap. A crash in between is
// settled from the saved parts by syncIntegration.
func (e *Engine) finishPart(ctx context.Context, s *projectState, item partReceipt) error {
	s.mu.Lock()
	s.Completed[item.ID], s.Failures = item, 0
	delete(s.Attempts, item.ID)
	err := e.saveLocked(ctx, s)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if item.Integration.Commit != "" {
		if err := e.cfg.Workspaces.Advance(ctx, item.Integration.Worktree.Project, item.Integration.Worktree.Base, item.Integration.Commit); err != nil {
			return err
		}
	}
	if err := e.cfg.Workspaces.Finish(item.Attempt); err != nil {
		return err
	}
	for _, part := range s.Plan.Parts {
		if part.ID != item.ID {
			continue
		}
		if err := e.partProgress(ctx, s, part, "merged", item.Summary, workspace.Worktree{}, item.Provider, item.Model); err != nil {
			return err
		}
		break
	}
	if !s.Plan.isSink(item.ID) {
		e.dropCopy(ctx, s, item.Attempt)
	}
	e.signal() // messages for the worker are the Lead's from now on
	return nil
}

// dropCopy removes a folder nothing uses any more. The other parts may still
// build for hours, and a copy can be large. That also takes a while, so the
// work doesn't wait for it; runParts does before it returns.
func (e *Engine) dropCopy(ctx context.Context, s *projectState, tree workspace.Worktree) {
	if _, err := os.Stat(tree.Path); err != nil {
		return // it is gone already
	}
	s.dropping.RLock()
	go func() {
		defer s.dropping.RUnlock()
		if err := e.cfg.Workspaces.Drop(context.WithoutCancel(ctx), s.ProjectID, append([]workspace.Worktree{tree}, tree.Siblings...)...); err != nil {
			slog.Warn("Slop Machine kept a copy it doesn't need for now", "folder", tree.Path, "error", err)
		}
	}()
}

func (s *projectState) waitForDrops() {
	s.dropping.Lock()
	defer s.dropping.Unlock()
}

// syncIntegration lines each folder's private integration ref up with the
// parts the saved milestone counts as done: the saved parts are the record,
// and Git's ref follows them after a crash or once a part was reopened.
func (e *Engine) syncIntegration(ctx context.Context, s *projectState) error {
	kept := make(map[string]bool, len(s.Completed))
	for id := range s.Completed {
		kept[id] = true
	}
	changed, err := e.lineUp(ctx, s, s.Plan, kept)
	if err != nil || !changed {
		return err
	}
	return e.save(ctx, s)
}

// lineUp puts each folder's private integration ref on the combined work of
// the kept parts, with Git's compare-and-swap (`update-ref new old`). They go
// on each other in the order they were combined in before, since a part may
// rest on what another one did without the plan saying so. Where a part between
// them went, Git combines those after it again. A part Git can't re-apply is
// no longer done, so its worker builds it again.
// It reports whether the finished parts changed, which the caller saves; after
// a crash before that, syncIntegration does the same from the saved ones.
func (e *Engine) lineUp(ctx context.Context, s *projectState, next plan, kept map[string]bool) (changed bool, err error) {
	for _, member := range s.Members {
		expected, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
		if err != nil {
			return changed, err
		}
		var parts []partSpec
		depth := map[string]int{}
		for _, part := range next.Parts {
			receipt, done := s.Completed[part.ID]
			project := receipt.Integration.Worktree.Project
			here := project.Equal(member.Repository) || len(s.Members) == 1 && project.Equal(workspace.Project{})
			if done && kept[part.ID] && here && receipt.Integration.Commit != receipt.Integration.Worktree.Base &&
				!e.cfg.Workspaces.Contains(ctx, member.Repository, member.start(), receipt.Integration.Commit) { // not one that is online
				parts = append(parts, part)
				if depth[part.ID], err = e.cfg.Workspaces.Depth(ctx, member.Repository, receipt.Integration.Commit); err != nil {
					return changed, err
				}
			}
		}
		slices.SortStableFunc(parts, func(a, b partSpec) int { return cmp.Compare(depth[a.ID], depth[b.ID]) })
		tip, moved := member.start(), map[string]workspace.Integration{}
		for _, part := range parts {
			before := s.Completed[part.ID].Integration
			if before.Worktree.Base == tip {
				tip = before.Commit
				continue
			}
			integration, err := e.cfg.Workspaces.Combine(ctx, member.Repository, tip, before.Worktree.Base, before.Commit, part.subject())
			if errors.Is(err, workspace.ErrConflict) {
				// Parts that built on it go too, in any folder.
				s.mu.Lock()
				s.reopen(next, part.ID)
				s.mu.Unlock()
				_, err := e.lineUp(ctx, s, next, kept)
				return true, err
			}
			if err != nil {
				return changed, fmt.Errorf("re-applying part %s: %w", part.ID, err)
			}
			moved[part.ID], tip = integration, integration.Commit
		}
		s.mu.Lock()
		for id, integration := range moved {
			receipt := s.Completed[id]
			receipt.Integration, changed = integration, true
			s.Completed[id] = receipt
		}
		s.mu.Unlock()
		if err := e.cfg.Workspaces.Advance(ctx, member.Repository, expected, tip); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

func (e *Engine) prepareCheckoutWorkspace(ctx context.Context, s *projectState, tree workspace.Worktree, seedFolders ...string) (store.ProjectWorkspace, error) {
	config, err := e.cfg.Store.ProjectWorkspace(ctx, s.ProjectID)
	if err != nil {
		return config, err
	}
	// Warm selections are relative to the primary project folder.
	if tree.Project.CommonDir != s.Repository.CommonDir {
		config.WarmFolders = nil
	}
	if err := e.cfg.Workspaces.PrepareWarmInputs(ctx, tree, config.WarmFolders, seedFolders...); err != nil {
		return config, fmt.Errorf("warm folder setup: %w", err)
	}
	return config, nil
}

func checkFailure(result checks.Result) error {
	return fmt.Errorf("check %q failed: %s", result.Command, strings.TrimSpace(result.Stdout+"\n"+result.Stderr))
}

func workerPartInput(packet, worktree, needs string, part partSpec) string {
	input := fmt.Sprintf("Your part is %s (%s). Work only in %s.\nGoal: %s\nRequirements:\n- %s\nThe rest of the project's state is in %s: the request, the plan, the Lead's notes and the finished parts. It is long, so search it for what you miss here.",
		part.ID, part.Title, worktree, part.Goal, needs, packet)
	if len(part.Submodules)+len(part.ReadSubmodules) > 0 {
		input += fmt.Sprintf("\nWritable submodules: %v. Read-only submodules: %v. These are local paths under your checkout; the app commits child changes and records the pointers.", part.Submodules, part.ReadSubmodules)
	}
	if part.Image {
		input += "\nYou have this part because you can generate pictures yourself, with image_gen. Use it where it gives the best result, and draw with code where that does. First open each reference picture the goal names with your tool for viewing images, view_image: image_gen goes by what you have looked at. The app puts what it makes into generated_images/ of your worktree: move it to the project's requested path. Then run the check. Show it in the chat."
	}
	return input
}
