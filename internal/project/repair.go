package project

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
)

// workFailure is the milestone's work failing: a part that failed, blocked
// or stalled, or a failing milestone check. The Lead decides what happens
// next, up to twice per milestone.
type workFailure struct{ cause error }

func (f *workFailure) Error() string { return f.cause.Error() }
func (f *workFailure) Unwrap() error { return f.cause }

func partExecutionError(part string, cause error) error {
	return &workFailure{cause: fmt.Errorf("part %s: %w", part, cause)}
}

func (e *Engine) repairWorkFailure(ctx context.Context, s *projectState, cause error) (bool, error) {
	var failure *workFailure
	if !errors.As(cause, &failure) || s.Repairs >= 2 ||
		s.Control != "" || s.Delivery != nil {
		return false, nil
	}
	packet, err := e.contextPacket(ctx, s)
	if err != nil {
		return true, err
	}
	// A waiting message reaches the Lead first; the failure is retried after it.
	channel, at, err := e.lead(ctx, s, filepath.Dir(packet))
	if err != nil {
		return true, err
	}
	defer e.leave(at)
	s.mu.Lock()
	s.Repairs++
	err = e.saveLocked(ctx, s)
	s.mu.Unlock()
	if err != nil {
		return true, err
	}
	prompt := fmt.Sprintf("The milestone's work failed. Project context: %s. Failure: %s. Return a revised plan for this milestone, or a blocking question.",
		packet, learningTail(cause.Error()))
	var output leadTurn
	err = e.askLead(ctx, channel, s, at, "Adapting after a failed check", prompt, &output, func() error {
		if output.Review != nil || output.Done {
			return errors.New("repair cannot review or complete an unchecked change")
		}
		if output.Plan == nil {
			for _, question := range output.Questions {
				if question.Blocking {
					return nil
				}
			}
			return errors.New("return a corrected plan, or a genuine blocking question")
		}
		return s.validateRevision(output, s.Plan.Milestone.Number)
	})
	if err != nil {
		return true, err
	}
	return true, e.applyLead(ctx, s, output, leadSource{key: fmt.Sprintf("repair:%d:%d", s.Plan.Revision, s.Repairs), messages: at.heard})
}
