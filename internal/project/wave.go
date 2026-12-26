package project

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// runningPart is a part whose worker is at work, until its result is in.
type runningPart struct {
	stop    context.CancelFunc
	dropped bool // the plan has no use for it any more
}

// runParts builds the milestone. It starts every part whose dependencies are
// done, combines each one as it finishes and starts the next, until all are
// done or the work waits. A part that stops goes to the Lead and holds up only
// what builds on it. A decision from the chat applies between two of these
// steps: the parts a new plan drops stop, those it keeps run on, and its new
// ones start at once. The worker slots bound how many run at the
// same time across all projects. Beside that, finished parts go online.
func (e *Engine) runParts(ctx context.Context, s *projectState, packet string) error {
	if err := e.syncIntegration(ctx, s); err != nil {
		return err
	}
	if pausing(ctx) == nil {
		ctx, _ = withPause(ctx)
	}
	changed, closeBuild := e.openBuild(s.ChannelID)
	defer closeBuild()
	running := map[string]*runningPart{}
	finished := make(chan startedPart)
	steps, published := make(chan func()), make(chan struct{})
	turn := func(step func() error) error {
		done := make(chan error, 1)
		select {
		case steps <- func() { done <- step() }:
			return <-done
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	fresh, publishing := true, false
	revision := s.Plan.Revision
	var failures error
	for {
		if s.Plan.Revision != revision {
			revision = s.Plan.Revision
			for id, part := range running {
				if !slices.Contains(s.Plan.Changes.Keep, id) {
					part.dropped = true
					part.stop()
				}
			}
			_, err := e.contextPacket(ctx, s) // workers read the plan there
			failures = errors.Join(failures, err)
		}
		s.left = slices.DeleteFunc(s.left, func(old partReceipt) bool {
			if running[old.ID] != nil {
				return false // it is still stopping
			}
			e.dropCopy(ctx, s, old.Attempt)
			return true
		})
		if failures == nil && ctx.Err() == nil {
			var ready []partSpec
			ready, failures = e.nextParts(ctx, s, running)
			for _, part := range ready {
				partCtx, stop := context.WithCancel(ctx)
				running[part.ID] = &runningPart{stop: stop}
				go func() { finished <- e.startPart(partCtx, s, part, packet) }()
			}
		}
		var look <-chan time.Time
		if s.online() && !publishing && failures == nil && ctx.Err() == nil && !s.onHold() {
			if wait := time.Until(e.publishesAt(s)); fresh || s.BranchMode.Left && wait <= 0 {
				fresh, publishing = false, true
				go func() {
					e.publish(ctx, s, turn)
					published <- struct{}{}
				}()
			} else if s.BranchMode.Left {
				look = time.After(wait)
			}
		}
		if len(running) == 0 && !publishing {
			s.waitForDrops()
			if err := errors.Join(ctx.Err(), failures); err != nil {
				return err
			}
			if len(s.Completed) < len(s.Plan.Parts) && s.Control == "" && e.hasOpenQuestion(ctx, s) {
				if err := e.showQuestion(ctx, s); err != nil {
					return err
				}
			}
			return e.flushCleanup(ctx, s)
		}
		select {
		case <-changed:
			failures = errors.Join(failures, e.applyHanded(ctx, s))
			s.setPause(ctx)
		case step := <-steps:
			step()
		case <-published:
			publishing = false
		case <-look:
		case item := <-finished:
			part := running[item.result.part.ID]
			part.stop()
			delete(running, item.result.part.ID)
			if ctx.Err() == nil && !part.dropped {
				// A part whose next turn a pause refused goes on after it.
				if err := e.settlePart(ctx, s, item, packet); !errors.Is(err, errInputPending) {
					failures = errors.Join(failures, err)
				}
				_, done := s.Completed[item.result.part.ID]
				fresh = fresh || done
			}
			if s.onHold() { // by the third failure in a row
				s.setPause(ctx)
			}
		}
	}
}

// nextParts are the parts that can start now. One that waits for the operator
// or the Lead can't.
func (e *Engine) nextParts(ctx context.Context, s *projectState, running map[string]*runningPart) ([]partSpec, error) {
	if err := e.offerPersonalSkills(ctx, s); err != nil || e.parked(ctx, s) {
		return nil, err
	}
	select {
	case <-pausing(ctx): // the press itself is applied next
		return nil, nil
	default:
	}
	pending, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return nil, err
	}
	held, _ := e.heldParts(ctx, s)
	held = append(held, s.stopped(pending)...)
	ready := slices.DeleteFunc(readyParts(s.Plan, s.Completed), func(part partSpec) bool {
		return running[part.ID] != nil || slices.Contains(held, part.ID)
	})
	if len(ready) == 0 {
		return nil, nil
	}
	if err := e.progress(ctx, s, "running", "Building milestone"); err != nil {
		return nil, err
	}
	waits, err := e.waits(ctx, s)
	if err != nil {
		return nil, err
	}
	for i, part := range ready {
		if ready[i], err = e.settlePartSkills(ctx, s, part); err != nil {
			return ready[:i], err
		}
		ready[i].waited = e.came(ctx, s, waits[part.ID])
	}
	_, err = e.contextPacket(ctx, s) // with the answers since the last one
	return ready, err
}

// startedPart is a part's run, or the preparation of its folder that failed.
type startedPart struct {
	result partResult
	setup  error
}

// startPart takes a worker slot, prepares the part's folder and runs its worker.
func (e *Engine) startPart(ctx context.Context, s *projectState, part partSpec, packet string) startedPart {
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-pausing(ctx):
		return startedPart{result: partResult{part: part, err: errInputPending}}
	case <-ctx.Done():
		return startedPart{result: partResult{part: part, err: ctx.Err()}}
	}
	prep, clear := e.activity(ctx, "", "Preparing the part's workspace", s.ChannelID, "thread:"+s.partID(part.ID))
	tree, resumed, err := e.prepareWavePart(prep, s, part)
	clear()
	// A part cancelled while its folder was prepared reports that instead.
	if err != nil || ctx.Err() != nil {
		return startedPart{result: partResult{part: part, tree: tree, err: ctx.Err()}, setup: err}
	}
	return startedPart{result: e.runPart(ctx, s, part, tree, resumed, packet)}
}

// settlePart combines a finished part, or says why its work can't go on.
func (e *Engine) settlePart(ctx context.Context, s *projectState, item startedPart, packet string) error {
	result := item.result
	if item.setup != nil && result.err == nil {
		return item.setup
	}
	s.mu.Lock()
	s.LearningEvidence = append(s.LearningEvidence, result.failures...)
	s.mu.Unlock()
	if e.switchProvider(ctx, s, result) {
		return nil // the part runs again on another provider
	}
	if errors.Is(result.err, errInputPending) {
		return result.err // Pause refused its next turn; Resume runs it
	}
	if result.err != nil {
		// A part that needs access waits for the one card; the rest of the
		// milestone runs on. A card answered before settles at once, and the
		// part runs as it decided.
		asked, err := e.pauseForPermission(ctx, s, result.err, result.part.ID)
		if err != nil {
			return err
		}
		if asked && s.Wait.asks() {
			return e.partProgress(ctx, s, result.part, "queued", "Waits for your Allow or Deny", result.tree, result.provider, result.model)
		}
		if asked {
			return nil
		}
		if _, limited := limitedProvider(result.err); limited {
			return errors.Join(partExecutionError(result.part.ID, result.err),
				e.partProgress(ctx, s, result.part, "queued", "Waits for new allowance", result.tree, result.provider, result.model))
		}
		return e.partStopped(ctx, s, result)
	}
	err := e.combine(ctx, s, result, packet)
	if err == nil || errors.Is(err, errInputPending) || ctx.Err() != nil {
		return err
	}
	// A part that is saved as finished but not on the project's tip yet stops
	// the others from building on a tip without it, until syncIntegration.
	_, limited := limitedProvider(err)
	if _, saved := s.Completed[result.part.ID]; saved || limited {
		return partExecutionError(result.part.ID, err)
	}
	result.err = fmt.Errorf("the finished part couldn't be combined with the others: %w", err)
	return e.partStopped(ctx, s, result)
}
