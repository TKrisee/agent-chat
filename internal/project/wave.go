package project

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type waveUpdate struct {
	MessageID        string
	Correction       string
	Revision         int
	Ordinary         bool
	Routed           bool
	KeepEdits        map[string]bool
	FallbackRestarts []string
	Output           leadTurn
}

func (u *waveUpdate) cancels(partID string) bool {
	return u != nil && u.Output.Plan != nil && slices.Contains(u.Output.Plan.Changes.Cancel, partID)
}

func (u *waveUpdate) interruptAffected(active map[string]context.CancelFunc) {
	for id, stop := range active {
		if u.cancels(id) {
			stop()
		}
	}
}

func (e *Engine) wakeWave(channelID string) {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	select {
	case e.waveWake[channelID] <- struct{}{}:
	default:
	}
}

func (e *Engine) runWave(ctx context.Context, s *projectState, wave []partSpec, trees []workspace.Worktree, packet string) ([]partResult, error) {
	inputWake := make(chan struct{}, 1)
	e.activeMu.Lock()
	if e.waveWake == nil {
		e.waveWake = make(map[string]chan struct{})
	}
	e.waveWake[s.ChannelID] = inputWake
	e.activeMu.Unlock()
	defer func() {
		e.activeMu.Lock()
		delete(e.waveWake, s.ChannelID)
		e.activeMu.Unlock()
	}()
	inputWake <- struct{}{} // Close the interval between the preflight read and wave registration.

	type finishedPart struct {
		index  int
		result partResult
	}
	finished := make(chan finishedPart, len(wave))
	cancel := make(map[string]context.CancelFunc, len(wave))
	steers := make(map[string]*waveSteer, len(wave))
	for i, part := range wave {
		steer := &waveSteer{}
		steers[part.ID] = steer
		workerCtx, stop := context.WithCancel(ctx)
		workerCtx = context.WithValue(workerCtx, waveSteerKey{}, steer)
		cancel[part.ID] = stop
		go func() {
			defer stop()
			finished <- finishedPart{index: i, result: e.runPart(workerCtx, s, part, trees[i], packet)}
		}()
	}

	results := make([]partResult, len(wave))
	var planningErr error
	remaining := len(wave)
	for remaining > 0 {
		select {
		case result := <-finished:
			results[result.index] = result.result
			remaining--
		case <-inputWake:
			if s.WaveUpdate != nil || planningErr != nil || ctx.Err() != nil {
				continue
			}
			var live []partSpec
			for _, part := range wave {
				if steers[part.ID].active() {
					live = append(live, part)
				}
			}
			planningErr = e.reviewWaveInput(ctx, s, packet, live)
			if planningErr != nil || s.WaveUpdate == nil {
				continue
			}
			for _, part := range wave {
				if !s.WaveUpdate.cancels(part.ID) {
					continue
				}
				steer := steers[part.ID]
				if steer.accept(ctx, s.WaveUpdate, part) {
					partID := store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID)
					message := store.Message{ID: s.WaveUpdate.MessageID, Author: store.Author{ID: s.RequesterID, Kind: "operator"}}
					e.receiveInput(ctx, inputReceipt{message: message, recipient: "worker:" + partID},
						&store.MessageSteering{Into: "worker", During: "active work"})
					if name := steer.workerName(); name != "" {
						_ = e.post(ctx, s, "Told "+name+" to follow the revised assignment.")
					}
					continue
				}
				if s.WaveUpdate.Routed {
					steer.requestRestart(s.WaveUpdate.KeepEdits[part.ID])
				}
				cancel[part.ID]()
			}
		}
	}
	return results, planningErr
}

func (e *Engine) reviewWaveInput(ctx context.Context, s *projectState, packet string, live []partSpec) error {
	inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return err
	}
	var message store.Message
	for _, input := range inputs {
		if input.ChannelID == s.ChannelID && !isNonWorkInput(input) && messageControl(input) == "" && !isAnswer(input) && input.TargetMemberID == "" && input.ThreadOf == "" && input.Skill == "" {
			message = input
			break
		}
	}
	if message.ID == "" {
		return nil
	}
	if len(live) != 0 && ordinaryWaveCorrection(message) {
		decision, routeErr := e.routeLiveCorrection(ctx, s, message, live)
		reason := "routing-error"
		if routeErr == nil {
			if decision.Image != nil {
				return e.operatorImage(ctx, s, message, *decision.Image)
			}
			if update := routedWaveUpdate(s, message, live, decision); update != nil {
				logWaveRoute("routed")
				return e.saveWaveUpdate(ctx, s, update)
			}
			switch decision.Route {
			case "new_scope":
				reason = "new-scope"
			case "question":
				reason = "question"
			case "no_live_part":
				reason = "no-live-part"
			default:
				reason = "revision-rejected"
			}
		} else {
			s.mu.Lock()
			quarantined := s.Quarantine != ""
			s.mu.Unlock()
			if quarantined {
				return routeErr
			}
		}
		logWaveRoute(reason)
	}
	channel, err := e.open(ctx, filepath.Dir(packet), "lead", "", "", false, turnScope{ProjectID: s.ProjectID, ReplyOnly: true, OfflineOnly: s.correctMilestoneActive(), mcpDirectory: s.Repository.Folder, mcpRepository: s.Repository, mcpChannels: []string{s.ChannelID}})
	if err != nil {
		return err
	}
	defer closeChannel(channel)
	prompt := fmt.Sprintf("Operator message %s while the app executes milestone %d revision %d: %s\nRead the current plan in %s. Answer questions in replies. If accepted work must change, revise this same milestone, keep unchanged parts and cancel only affected parts (including dependents of replaced parts). The app will interrupt canceled active attempts once the revision is saved. Do not review or approve delivery here. Handle only this operator message.",
		message.ID, s.Plan.Milestone.Number, s.Plan.Revision, message.Text, packet)
	if ordinaryWaveCorrection(message) && len(s.Plan.Parts) == 1 {
		prompt += "\nIf just this part's goal or check changes, cancel and re-add the same part ID. Put the complete corrected instructions in its goal. Keep unchanged worker settings and dependencies."
	}
	if message.ThreadOf != "" {
		prompt += "\nThe operator directed this message to part " + message.ThreadOf + "."
	}
	var output leadTurn
	ctx = context.WithValue(ctx, privateTurnKey{}, true) // Later messages stay queued for their own validated decision.
	ctx = context.WithValue(ctx, receiptKey{}, inputReceipt{message: message, recipient: "lead:" + s.ProjectID})

	if err := e.askLead(ctx, channel, s, "Reviewing an operator correction", prompt, &output, func() error {
		if output.Image != nil {
			return validateImageReply(output, message)
		}
		if output.Review != nil || output.Done {
			return errors.New("in-flight corrections cannot review or complete a milestone")
		}
		if output.Plan != nil {
			return validatePlan(*output.Plan, &s.Plan, s.Roadmap[s.Plan.Milestone.Number-1])
		}
		return nil
	}); err != nil {
		return err
	}
	if output.Image != nil {
		return e.operatorImage(ctx, s, message, *output.Image)
	}
	return e.saveWaveUpdate(ctx, s, &waveUpdate{MessageID: message.ID, Correction: message.Text,
		Revision: s.Plan.Revision, Output: output, FallbackRestarts: replacedLiveParts(live, output.Plan)})
}

func (e *Engine) saveWaveUpdate(ctx context.Context, s *projectState, update *waveUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.WaveUpdate = update
	if err := e.saveLocked(ctx, s, ""); err != nil {
		s.WaveUpdate = nil
		return err
	}
	return nil
}

func (e *Engine) finishWaveUpdate(ctx context.Context, s *projectState, adopted ...partResult) error {
	update := s.WaveUpdate
	if update == nil {
		return nil
	}
	if update.Revision != s.Plan.Revision {
		return errors.New("saved operator revision no longer matches the running wave")
	}
	if s.Advance != nil {
		if err := e.finishPart(ctx, s); err != nil {
			return err
		}
	}
	source := "input:" + update.MessageID
	if err := e.saveQuestions(ctx, s, update.Output.Questions, source); err != nil {
		return err
	}
	if err := e.replies(ctx, s, update.Output, source, store.Message{}); err != nil {
		return err
	}
	previousPlan, previousCompleted, previousAttempts := s.Plan, maps.Clone(s.Completed), maps.Clone(s.Attempts)
	previousNarrow, previousEvidence, previousRecheck := s.Narrow, s.NarrowEvidence, s.RecheckRequested
	previousAssumptions, previousCorrections := s.Assumptions, s.LearningCorrections
	previousPins := s.PartSkills
	previousRestarts := maps.Clone(s.RestartedParts)
	previousRetained := slices.Clone(s.Retained)
	previousRouted := slices.Clone(s.RoutedResults)
	if update.Output.Plan != nil {
		if err := e.stageRevision(ctx, s, *update.Output.Plan); err != nil {
			return err
		}
		transferred := make(map[string]partResult, len(adopted))
		for _, result := range adopted {
			index := slices.IndexFunc(update.Output.Plan.Parts, func(part partSpec) bool { return part.ID == result.part.ID })
			if index < 0 {
				continue
			}
			member, err := s.member(update.Output.Plan.Parts[index].Folder)
			if err != nil || result.tree.Project != member.Repository {
				continue
			}
			if result.steered || e.canReuseStoppedAttempt(ctx, s, result) {
				transferred[result.part.ID] = result
				delete(s.Attempts, result.part.ID)
			}
		}
		applyRevision(s, *update.Output.Plan)
		for _, result := range adopted {
			if _, ok := transferred[result.part.ID]; !ok {
				continue
			}
			s.Attempts[result.part.ID] = result.tree
			if result.steered {
				s.RoutedResults = append(s.RoutedResults, routedPartResult{
					Revision: s.Plan.Revision, ID: result.part.ID, Tree: result.tree, Commit: result.commit,
					Check: result.check, Attempt: result.attempt, Provider: result.provider, Model: result.model,
					WorkerName: result.workerName, Summary: result.summary, WorkerObservedProof: result.observedProof,
				})
			}
		}
		restarted := update.FallbackRestarts
		if update.Routed {
			restarted = update.Output.Plan.Changes.Add
		}
		if len(restarted) > 0 {
			if s.RestartedParts == nil {
				s.RestartedParts = make(map[string]string)
			}
			for _, id := range restarted {
				if !transferred[id].steered {
					s.RestartedParts[id] = update.MessageID
				}
			}
		}
		if e.cfg.Skills != nil {
			s.LearningCorrections = append(s.LearningCorrections, learningTail(update.Correction))
		}
	}
	s.Assumptions = append(s.Assumptions, update.Output.Assumptions...)
	s.WaveUpdate = nil
	if err := e.save(ctx, s, update.MessageID); err != nil {
		s.WaveUpdate = update
		s.Plan, s.Completed, s.Attempts = previousPlan, previousCompleted, previousAttempts
		s.Narrow, s.NarrowEvidence, s.RecheckRequested = previousNarrow, previousEvidence, previousRecheck
		s.Assumptions, s.LearningCorrections, s.RevisionAdvance = previousAssumptions, previousCorrections, nil
		s.RestartedParts, s.Retained, s.RoutedResults = previousRestarts, previousRetained, previousRouted
		s.PartSkills = previousPins
		return err
	}
	if err := e.finishRevision(ctx, s); err != nil {
		return err
	}
	if update.Output.Plan != nil {
		return e.projectPlan(ctx, s)
	}
	return nil
}

func replacedLiveParts(live []partSpec, next *plan) []string {
	if next == nil {
		return nil
	}
	var restarted []string
	for _, part := range live {
		if slices.Contains(next.Changes.Cancel, part.ID) && slices.Contains(next.Changes.Add, part.ID) {
			restarted = append(restarted, part.ID)
		}
	}
	return restarted
}

func logWaveRoute(reason string) {
	if os.Getenv("AGENTCHAT_BENCHMARK_TIMINGS") == "1" {
		fmt.Fprintf(os.Stderr, "agentchat-benchmark stage=correction-route reason=%s elapsed_ms=0\n", reason)
	}
}
