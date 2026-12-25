package project

import (
	"context"
	"errors"
	"sync"

	"github.com/TKrisee/slop-machine/internal/store"
)

var errInputPending = errors.New("work deferred until queued project input is handled")

// messageControl names the control a message carries. The text never does:
// slash commands and buttons send an action.
func messageControl(message store.Message) string {
	if message.Action != nil {
		switch message.Action.Kind {
		case "pause", "stop", "resume", "remove":
			return message.Action.Kind
		}
	}
	return ""
}

// pauseSwitch is on while a job is paused: its running turns finish and no
// new one starts. Stop and Remove cancel.
type pauseSwitch struct {
	mu   sync.Mutex
	isOn bool
	on   chan struct{} // closed while it is on
}

type pausingKey struct{}

func withPause(ctx context.Context) (context.Context, *pauseSwitch) {
	pause := &pauseSwitch{on: make(chan struct{})}
	return context.WithValue(ctx, pausingKey{}, pause), pause
}

func (p *pauseSwitch) turn(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if on != p.isOn {
		if p.isOn = on; on {
			close(p.on)
		} else {
			p.on = make(chan struct{})
		}
	}
}

// setPause turns the job's pause on or off, as the project's state says.
func (s *projectState) setPause(ctx context.Context) {
	if pause, ok := ctx.Value(pausingKey{}).(*pauseSwitch); ok {
		pause.turn(s.onHold())
	}
}

// pausing is closed while the job is paused.
func pausing(ctx context.Context) <-chan struct{} {
	p, _ := ctx.Value(pausingKey{}).(*pauseSwitch)
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.on
}

func (e *Engine) preempt(channel, command string) {
	e.activeMu.Lock()
	halt := e.active[channel]
	e.activeMu.Unlock()
	if halt != nil {
		halt(command)
	}
}

func (e *Engine) handleControl(ctx context.Context, s *projectState, message store.Message, command string) error {
	if command == "remove" {
		return e.handleRemoval(ctx, s, message)
	}
	switch command {
	case "stop", "pause":
		s.mu.Lock()
		s.Control, s.ControlSeq = command, message.Seq
		s.mu.Unlock()
		if err := e.save(ctx, s, message.ID); err != nil {
			return err
		}
		e.releaseLead(s.ProjectID)
		if command == "stop" {
			if err := e.progress(ctx, s, "paused", "Stopped"); err != nil {
				return err
			}
			return e.post(ctx, s, "Project stopped. The files made so far are kept, and Resume goes on from them.")
		}
		if err := e.progress(ctx, s, "paused", "Paused"); err != nil {
			return err
		}
		return e.post(ctx, s, "Project paused. Whoever is at work finishes that first. Nothing new starts until you press Resume.")
	case "resume":
		s.goOn(message)
		if err := e.save(ctx, s, message.ID); err != nil {
			return err
		}
		if e.hasOpenQuestion(ctx, s) {
			return errors.Join(e.showQuestion(ctx, s), e.post(ctx, s, "Project resumed. The open question still waits for your answer."))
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
