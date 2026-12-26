package project

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/platform"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

func (e *Engine) execute(ctx context.Context, s *projectState) error {
	if until := s.until(); !until.IsZero() && !time.Now().Before(until) && s.Control == "" {
		s.resume()
		return e.save(ctx, s)
	}
	if err := e.showWait(ctx, s); err != nil {
		return err
	}
	if e.hasOpenQuestion(ctx, s) {
		return errors.Join(e.save(ctx, s), e.showQuestion(ctx, s), e.flushCleanup(ctx, s))
	}
	if s.Done || e.parked(ctx, s) {
		return errors.Join(e.flushCleanup(ctx, s), e.mergeStackedChildren(ctx, s))
	}
	err := e.executeMilestone(ctx, s)
	if refused := (*workspace.DeliveryRefusedError)(nil); errors.As(err, &refused) && ctx.Err() == nil {
		err = e.settleRefusedDelivery(ctx, s, refused)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var lowDisk *platform.LowDiskError
		if errors.As(err, &lowDisk) {
			return e.waitForStorage(ctx, s, lowDisk)
		}
		if errors.Is(err, errInputPending) {
			return err // the run loop hands the queued message to the Lead first
		}
		if wait, waitErr := e.waitOn(ctx, s, err); wait != "" {
			return waitErr
		}
		if handled, repairErr := e.repairWorkFailure(ctx, s, err); handled {
			if repairErr == nil || errors.Is(repairErr, errInputPending) {
				return repairErr
			}
			err = errors.Join(err, repairErr)
		}
		// A failed or stalled turn runs again in a fresh session on the next
		// pass. It shares the milestone's two repairs, then the project pauses.
		var turn *modelOutcomeError
		if (errors.As(err, &turn) || errors.Is(err, errInvalidResult)) && s.Repairs < 2 && s.Control == "" {
			slog.Warn("A turn failed and runs again", "project", s.ProjectID, "error", err)
			s.Repairs++
			e.releaseLead(s.ProjectID)
			return errors.Join(e.save(ctx, s), e.progress(ctx, s, "running", "Trying the lead's turn again"))
		}
		return e.pauseOnFailure(ctx, s, err)
	}
	return nil
}

// pauseOnFailure pauses the project on a failure nothing else handled. An
// open access card stays the wait, and answering it lets the work go on,
// so then the message says that instead of asking for Resume.
func (e *Engine) pauseOnFailure(ctx context.Context, s *projectState, err error) error {
	detail := learningTail(err.Error())
	s.pause(time.Time{}, detail)
	brief := "The milestone is paused. Review the details before resuming."
	if s.Starting {
		brief = "I couldn't finish reading your request. Press Resume to try again."
	}
	if s.Wait.asks() {
		brief = "The milestone hit a problem. It goes on when you answer the open question."
	}
	journalErr := e.save(ctx, s)
	viewErr := e.cfg.Store.SetProjectProgress(ctx, s.ProjectID, store.ProjectProgress{
		Status: "blocked", StatusText: brief, Detail: detail, Rev: s.Plan.Revision, Milestone: s.milestoneSummary(),
	})
	_, postErr := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
		ChannelID: s.ChannelID, Text: brief, Detail: detail,
	})
	return errors.Join(journalErr, viewErr, postErr) // the pause holds the work, not the error
}

func (e *Engine) executeMilestone(ctx context.Context, s *projectState) error {
	if s.Starting {
		return e.prepareStart(ctx, s)
	}
	if err := errors.Join(e.flushCleanup(ctx, s), e.mergeStackedChildren(ctx, s)); err != nil {
		return err
	}
	if s.Delivery != nil {
		// Files put aside before a crash come back first.
		if err := e.bringBack(ctx, s, s.Delivery); err != nil {
			return err
		}
		return e.deliver(ctx, s)
	}

	if s.BranchMode == nil || s.BranchMode.Number != s.Plan.Milestone.Number {
		if waiting, err := e.judgeOperatorChanges(ctx, s); err != nil || waiting {
			return err
		}
	}
	if err := e.prepareMilestoneMode(ctx, s); err != nil {
		return err
	}

	_, clearSetup := e.activity(ctx, "App", "The app is preparing the milestone", s.ChannelID)
	defer clearSetup()
	if err := e.projectPlan(ctx, s); err != nil {
		return err
	}
	if err := e.progress(ctx, s, "running", "Building milestone"); err != nil {
		return err
	}
	packet, err := e.contextPacket(ctx, s)
	if err != nil {
		return err
	}
	clearSetup()
	if err := e.runParts(ctx, s, packet); err != nil {
		return err
	}
	if e.parked(ctx, s) || len(s.Completed) < len(s.Plan.Parts) {
		return nil // a wait, or a decision the next pass runs
	}
	if err := e.inputQueued(ctx, s); err != nil {
		return err // such as a Pause that came as the last part went in
	}
	if err := e.prepareDelivery(ctx, s); err != nil {
		return err
	}
	return e.deliver(ctx, s)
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
	_, roadmap := state.changedRoadmap(output.Roadmap)
	last := current.Milestone.Number == len(roadmap)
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
		return state.validateRevision(output, current.Milestone.Number+1)
	case "rework":
		if output.Done || output.Plan == nil {
			return errors.New("rework requires a revised current milestone")
		}
		return state.validateRevision(output, current.Milestone.Number)
	default:
		return errors.New("review verdict must be accept or rework")
	}
}

// applyRevision makes next the plan. A new milestone starts with fresh
// turn and repair counts. Work the Lead adds to this one brings its turns. What
// a failure or the Lead's review adds doesn't, or that could go on for ever.
func applyRevision(s *projectState, next plan) {
	if next.Milestone.Number != s.Plan.Milestone.Number {
		s.Turns, s.Allowance, s.Repairs, s.Failures = 0, 3*len(next.Parts)+6, 0, 0
	} else {
		next.FollowUpPR = cmp.Or(next.FollowUpPR, s.Plan.FollowUpPR)
		if s.Failures == 0 && len(s.Completed) < len(s.Plan.Parts) {
			s.Allowance = max(s.Allowance, 3*len(next.Parts)+6)
		}
	}
	kept := map[string]partReceipt{}
	attempts := map[string]workspace.Worktree{}
	for _, id := range next.Changes.Keep {
		if receipt, ok := s.Completed[id]; ok {
			kept[id] = receipt
		}
		if tree, ok := s.Attempts[id]; ok {
			attempts[id] = tree
		}
	}
	// An unfinished part that is listed again goes on in its folder, unless
	// it now builds on other work.
	for _, part := range next.Parts {
		tree, unfinished := s.Attempts[part.ID]
		i := slices.IndexFunc(s.Plan.Parts, func(old partSpec) bool { return old.ID == part.ID })
		if unfinished && next.Milestone.Number == s.Plan.Milestone.Number && i >= 0 && sameGround(s.Plan.Parts[i], part, next.Changes.Keep) {
			attempts[part.ID] = tree
		}
	}
	for id, tree := range s.Attempts {
		if attempts[id].Path != tree.Path {
			s.left = append(s.left, partReceipt{ID: id, Attempt: tree})
		}
	}
	for id, receipt := range s.Completed {
		if _, ok := kept[id]; !ok || !next.isSink(id) {
			s.left = append(s.left, receipt)
		}
	}
	s.Completed = kept
	s.Attempts = attempts
	if next.Workspace == nil {
		next.Workspace = s.Plan.Workspace
	}
	s.setPlan(next)
}

// setPlan also gives the milestone in the roadmap the plan's words.
func (s *projectState) setPlan(next plan) {
	s.Plan = next
	target := &s.Roadmap[next.Milestone.Number-1]
	target.Name, target.Title, target.TryIt = next.Milestone.Name, next.Milestone.Title, next.Milestone.TryIt
}

// sameGround reports whether a part listed again starts from the same files:
// the same submodules, and the same parts below it, which all stay.
func sameGround(old, next partSpec, kept []string) bool {
	return slices.Equal(old.Submodules, next.Submodules) && slices.Equal(old.ReadSubmodules, next.ReadSubmodules) &&
		slices.Equal(old.Dependencies, next.Dependencies) &&
		!slices.ContainsFunc(next.Dependencies, func(id string) bool { return !slices.Contains(kept, id) })
}

// askLead runs a Lead turn. Chat messages reach it at its next step, and at
// keeps them for the caller; a turn without at takes none.
func (e *Engine) askLead(ctx context.Context, channel runner.Channel, s *projectState, at *seat, doing, prompt string, out *leadTurn, valid func() error) error {
	if at != nil {
		ctx = context.WithValue(ctx, seatKey{}, at)
	}
	ctx, clear := e.activity(ctx, "Lead", "Lead is "+strings.ToLower(doing), s.ChannelID)
	defer clear()
	servers, err := e.cfg.Store.MCPPermissionServers(ctx, s.ProjectID)
	if err != nil {
		return err
	}
	prompt += connectorPlanningNote(servers) + e.personalSkillPlanningNote()
	access, err := e.cfg.Store.ProjectWorkspace(ctx, s.ProjectID)
	if err != nil {
		return err
	}
	chat, err := e.leadChat(ctx, s, at)
	if err != nil {
		return err
	}
	prompt += chat
	prompt += fmt.Sprintf("\nCurrent project worker settings: home_folder=%t, outside_sandbox=%t.", access.UseHomeFolder, access.ChecksOutsideSandbox)
	ask := func(current runner.Channel) error {
		if err := e.leadProgress(ctx, s, "running", doing, current); err != nil {
			return err
		}
		policy, err := e.costFor(ctx, s.ProjectID)
		if err == nil {
			err = e.askValid(ctx, current, s, "LeadTurn", prompt+e.costGuidance(ctx, policy, fmt.Sprintf("lead:%s:%d", s.ProjectID, s.Plan.Revision)), out, func() error {
				current := s.Plan
				if out.Plan != nil {
					out.Plan.fillKept(s.Plan)
					current = *out.Plan
				}
				if out.Start != nil && !s.Starting {
					return errors.New("the project has started, so change its plan instead of the start card")
				}
				if err := validateQuestions(out.Questions, current); err != nil {
					return err
				}
				if err := e.validateReplies(ctx, s, out); err != nil {
					return err
				}
				if err := e.validateNotes(ctx, s, out); err != nil {
					return err
				}
				if err := s.validateMemberPlan(out.Plan); err != nil {
					return err
				}
				if err := valid(); err != nil {
					return err
				}
				if err := e.validatePrograms(ctx, out.Plan); err != nil {
					return err
				}
				if out.Plan != nil && out.Plan.Workspace != nil {
					if err := e.cfg.Workspaces.ValidateWarmFolders(ctx, s.Repository, out.Plan.Workspace.Folders); err != nil {
						return err
					}
				}
				return validatePlanCost(out.Plan, policy)
			})
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return errors.Join(err, e.leadProgress(closeCtx, s, "idle", "", current))
	}
	err = ask(channel)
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
	return e.cfg.Store.SetProjectProgress(ctx, s.ProjectID, store.ProjectProgress{
		Status: status, StatusText: text, Rev: s.Plan.Revision, Milestone: s.milestoneSummary(),
	})
}

// milestoneSummary is the milestone being built, or nil before the start.
func (s *projectState) milestoneSummary() *store.MilestoneSummary {
	if s.Starting {
		return nil
	}
	return &store.MilestoneSummary{Index: s.Plan.Milestone.Number, Total: len(s.Roadmap), Title: s.Plan.Milestone.Title}
}

// lead opens the Lead's own session for a turn of the project's work, and
// takes its seat until the caller leaves it.
func (e *Engine) lead(ctx context.Context, s *projectState, path string, readRoots ...string) (runner.Channel, *seat, error) {
	if err := e.inputQueued(ctx, s); err != nil {
		return nil, nil, err
	}
	at := e.takeLead(s)
	if at == nil {
		return nil, nil, errInputPending
	}
	channel, err := e.leadSession(ctx, s, path, readRoots)
	if err != nil {
		e.leave(at)
		return nil, nil, err
	}
	return channel, at, nil
}

func (e *Engine) leadSession(ctx context.Context, s *projectState, path string, readRoots []string) (runner.Channel, error) {
	_, generation, err := e.cfg.Store.MCPRuntimeCatalog(ctx, s.ProjectID, "lead")
	if err != nil {
		return nil, err
	}
	generation += ":" + e.chatter(ctx)
	e.leadMu.Lock()
	channel := e.leads[s.ProjectID]
	previousGeneration := e.leadMCP[s.ProjectID]
	e.leadMu.Unlock()
	if channel != nil {
		provider, _, _ := actualChoice(channel, "")
		if previousGeneration == generation && (provider != "claude" || len(readRoots) == 0) {
			return channel, nil
		}
		e.releaseLead(s.ProjectID)
	}
	fresh, err := e.openLead(ctx, s, path, readRoots)
	if err != nil {
		return nil, err
	}
	e.leadMu.Lock()
	e.leads[s.ProjectID] = fresh
	e.leadMCP[s.ProjectID] = generation
	e.leadMu.Unlock()
	return fresh, nil
}

func (e *Engine) openLead(ctx context.Context, s *projectState, path string, readRoots []string) (runner.Channel, error) {
	return e.open(ctx, path, "lead", "high", "", false, turnScope{ProjectID: s.ProjectID, ReadRoots: readRoots, mcpDirectory: s.Repository.Folder, appTools: e.leadTools(s)})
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
	projects := slices.Collect(maps.Keys(e.leads))
	e.leadMu.Unlock()
	for _, id := range projects {
		e.releaseLead(id)
	}
}
