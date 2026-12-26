package project

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/store"
)

// errBlocked is a worker that can't go on without an answer or something else
// it lacks. It hasn't failed.
var errBlocked = errors.New("worker blocked")

// stoppedNote begins the ID of the app's note to the Lead that a part stopped,
// or without a part's ID that nothing can go on before the Lead has looked.
// The part waits until the Lead has handled the note, its one record.
const stoppedNote = "stopped:"

// stopped lists the plan's parts that wait for the Lead's word on how they go
// on.
func (s *projectState) stopped(pending []store.Message) (parts []string) {
	for _, part := range s.Plan.Parts {
		_, done := s.Completed[part.ID]
		if !done && slices.ContainsFunc(pending, func(m store.Message) bool {
			return m.ChannelID == s.ChannelID && (strings.HasPrefix(m.ClientID, stoppedNote+part.ID+":") || strings.HasPrefix(m.ClientID, stoppedNote+":"))
		}) {
			parts = append(parts, part.ID)
		}
	}
	return parts
}

// partStopped has the Lead decide at once how a part goes on, while the rest
// of the milestone runs. The third failure in a row, with no part finished in
// between, pauses the project: a large milestone may have more of them, but not
// one where nothing works. Several before the Lead has looked count as one.
func (e *Engine) partStopped(ctx context.Context, s *projectState, r partResult) error {
	pending, err := e.cfg.Store.PendingProjectInputs(ctx)
	err = errors.Join(err, e.partProgress(ctx, s, r.part, "blocked", r.err.Error(), r.tree, r.provider, r.model))
	if err != nil || s.paused() {
		return err
	}
	if !errors.Is(r.err, errBlocked) && len(s.stopped(pending)) == 0 {
		if s.Failures >= 2 || errors.Is(r.err, errAllowance) {
			return e.pauseOnFailure(ctx, s, r.err)
		}
		s.mu.Lock()
		s.Failures++
		err = e.saveLocked(ctx, s)
		s.mu.Unlock()
	}
	_, sendErr := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: s.ChannelID, ClientID: stoppedNote + r.part.ID + ":" + rand.Text(), TargetMemberID: leadID(s.ProjectID),
		Text: "The work on “" + r.part.Title + "” can't go on yet. The Lead looks at it.", Detail: "Part " + r.part.ID + ": " + learningTail(r.err.Error())})
	e.signal()
	return errors.Join(err, sendErr)
}

// settled checks that the Lead's turn says how each part goes on that stopped.
// One it says nothing about waits for the answer to its worker's own question.
func (e *Engine) settled(ctx context.Context, s *projectState, out leadTurn, heard []store.Message) error {
	stopped := s.stopped(heard)
	held, all := e.heldParts(ctx, s)
	if out.Plan != nil || all || len(stopped) == 0 {
		return nil
	}
	if slices.ContainsFunc(heard, func(m store.Message) bool { return strings.HasPrefix(m.ClientID, stoppedNote+":") }) &&
		!slices.ContainsFunc(out.Questions, func(q question) bool { return q.Blocking && len(q.Parts) == 0 }) {
		return errors.New("nothing goes on as planned: return a revised plan, or a blocking question without parts")
	}
	pending, err := e.cfg.Store.PendingProjectInputs(ctx)
	for _, id := range stopped {
		worker, memberErr := e.cfg.Store.Member(ctx, s.ProjectID, workerID(s.partID(id)))
		if memberErr == nil && !slices.Contains(held, id) &&
			!slices.ContainsFunc(out.Questions, func(q question) bool { return q.Blocking && (len(q.Parts) == 0 || slices.Contains(q.Parts, id)) }) &&
			!slices.ContainsFunc(out.Replies, func(r reply) bool { return slices.Contains(r.To, worker.Name) }) &&
			!slices.ContainsFunc(pending, func(m store.Message) bool { return m.TargetMemberID == worker.ID }) {
			waits, waitErr := e.cfg.Store.WaitForAnswer(ctx, s.ChannelID, worker.ID, id)
			if err = errors.Join(err, waitErr); waits {
				continue
			}
			err = errors.Join(err, fmt.Errorf("say how the stopped part %s goes on: a reply to %s, a revised plan, or a blocking question that names it in parts", id, worker.Name))
		}
	}
	return err
}

// workFailure is the milestone's work failing: a finished part that isn't on
// the project's tip yet, or a failing milestone check. The Lead decides what
// happens next, up to twice per milestone.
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
