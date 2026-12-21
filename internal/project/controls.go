package project

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

var errInputPending = errors.New("publication deferred until queued project input is reviewed")

func messageControl(message store.Message) string {
	if message.Skill != "" {
		return ""
	}
	if message.Action != nil {
		switch message.Action.Kind {
		case "pause", "stop", "resume":
			return message.Action.Kind
		default:
			return ""
		}
	}
	return controlCommand(message.Text)
}

func controlCommand(text string) string {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "stop", "/stop":
		return "stop"
	case "pause", "/pause":
		return "pause"
	case "resume", "/resume":
		return "resume"
	default:
		return ""
	}
}

func stopsWork(cmd string) bool { return cmd == "stop" || cmd == "pause" }

func (e *Engine) preempt(channel string) {
	e.activeMu.Lock()
	cancel := e.active[channel]
	e.activeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *Engine) handleControl(ctx context.Context, s *projectState, message store.Message, command string) error {
	if s == nil {
		if err := e.cfg.Store.MarkProjectInput(ctx, message.ID); err != nil {
			return err
		}
		_, err := e.cfg.Store.SendAppMessage(ctx, message.Author.ID, store.AppMessageInput{
			ChannelID: message.ChannelID, RequesterID: message.Author.ID, Text: "Use this control in a project chat.",
		})
		return err
	}
	switch command {
	case "stop", "pause":
		s.Control = command
		s.Parked = true
		if s.MultiDelivery != nil {
			s.MultiDelivery.ResumeBefore = 0
		}
		if err := e.save(ctx, s, message.ID); err != nil {
			return err
		}
		e.releaseLead(s.ProjectID)
		if command == "stop" {
			if err := e.progress(ctx, s, "paused", "Stopped"); err != nil {
				return err
			}
			return e.post(ctx, s, "Project stopped. Unfinished work is preserved.")
		}
		if err := e.progress(ctx, s, "paused", "Paused"); err != nil {
			return err
		}
		return e.post(ctx, s, "Project paused. Unfinished work is preserved.")
	case "resume":
		if unsafeOnRestart(s) {
			if err := e.save(ctx, s, message.ID); err != nil {
				return err
			}
			return e.post(ctx, s, "Agent Chat cannot resume until it confirms the previous worker has stopped. The worktree remains quarantined.")
		}
		s.Control = ""
		s.Parked = hasOpenQuestion(s)
		s.WakeAt = time.Time{}
		s.RecheckRequested = true
		if s.MultiDelivery != nil {
			s.MultiDelivery.ResumeBefore = message.Seq
		}
		// Only explicit resume can clear a dirty-target or stopped delivery hold.
		s.Hold = ""
		if err := e.save(ctx, s, message.ID); err != nil {
			return err
		}
		if hasOpenQuestion(s) {
			return e.progress(ctx, s, "waiting", "Waiting for your answer")
		}
		if s.Done {
			return e.post(ctx, s, "This project's roadmap is already delivered.")
		}
		if err := e.progress(ctx, s, "running", "Resuming"); err != nil {
			return err
		}
		return e.post(ctx, s, "Project resumed.")
	default:
		return errors.New("unknown project control")
	}
}

func (e *Engine) queueNotice(ctx context.Context, state *projectState, message store.Message) error {
	// A compatible live lead turn may receive the message as a steer. Its
	// receipt still stays in the durable queue until the next validated action.
	// This makes a lost acknowledgement or a late end harmless to publication.
	if isAnswer(message) {
		return nil
	}
	if message.TargetMemberID != "" && workerTarget(message) == "" {
		return e.post(ctx, state, "Private message queued for the lead.")
	}
	key := state.ChannelID
	role := "lead"
	if target := workerTarget(message); target != "" {
		key, role = target, "worker"
	}
	e.activeMu.Lock()
	turn := e.steerable[key]
	if chatter := e.steerChatter[key]; turn != nil && chatter != nil {
		chatter.steered.Store(true)
		if message.TargetMemberID != "" || message.ThreadOf != "" {
			chatter.muted.Store(true)
		}
	}
	e.activeMu.Unlock()
	if turn != nil {
		_, operatorInput, invocationErr := e.invocation(ctx, message)
		if invocationErr != nil {
			return nil // The durable queued input is rejected or retried by its owner.
		}
		steerCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := turn.Steer(steerCtx, "Operator message "+message.ID+": "+operatorInput+"\nAcknowledge this change; app acceptance is gated by the durable message queue.")
		cancel()
		if err == nil {
			recipient := "lead:" + state.ProjectID
			if role == "worker" {
				recipient = "worker:" + key
			}
			e.receiveInput(ctx, inputReceipt{message: message, recipient: recipient},
				&store.MessageSteering{Into: role, During: "active work"})

			return e.post(ctx, state, "Sent the message to the running "+role+". It is queued for review before publication.")
		}
	}
	return e.post(ctx, state, "Message queued for the "+role+". It will be reviewed before publication.")
}

func unsafeOnRestart(s *projectState) bool {
	if len(s.InFlight) > 0 && s.Quarantine == "" {
		s.Quarantine = "A recorded provider turn has no verified terminal event."
	}
	return s.Quarantine != ""
}
