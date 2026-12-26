package project

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/TKrisee/slop-machine/internal/runner"
)

// The engine tests' fake provider. A test scripts only what the provider
// answers; every assertion is about what the app does with that answer.

// scriptedRunner is a fake provider: each session the app opens gets the
// channel the function returns.
type scriptedRunner func(context.Context, runner.SessionOptions) (runner.Channel, error)

func (f scriptedRunner) Open(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	return f(ctx, opts)
}

func (scriptedRunner) Close() error { return nil }

// scriptedChannel is a fake provider session: each turn the app starts gets
// the turn the function returns.
type scriptedChannel func(context.Context, runner.TurnOptions) (*runner.Turn, error)

func (f scriptedChannel) Start(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
	return f(ctx, turn)
}

func (scriptedChannel) Close(context.Context) error { return nil }

// scriptedTurn is a turn that sends events and closes.
func scriptedTurn(events ...runner.Event) *runner.Turn {
	sent := make(chan runner.Event, len(events))
	for _, event := range events {
		sent <- event
	}
	close(sent)
	return &runner.Turn{Events: sent}
}

// finalTurn is a completed turn whose final answer is the JSON text data.
func finalTurn(data []byte) *runner.Turn {
	return scriptedTurn(runner.Event{Kind: runner.EventFinal, Data: data},
		runner.Event{Kind: runner.EventEnd, Outcome: runner.OutcomeCompleted})
}

// jsonTurn is a completed turn whose final answer is answer as JSON.
func jsonTurn(answer any) (*runner.Turn, error) {
	data, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	return finalTurn(data), nil
}

// policyFixtureRunner records every session and turn and answers each turn
// with response, or with an empty Lead turn when response is empty.
type policyFixtureRunner struct {
	opens    []runner.SessionOptions
	turns    []runner.TurnOptions
	response string
	calls    int
}

func (r *policyFixtureRunner) Open(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	r.opens = append(r.opens, opts)
	return policyFixtureChannel{runner: r}, nil
}

func (r *policyFixtureRunner) Close() error { return nil }

type policyFixtureChannel struct{ runner *policyFixtureRunner }

func (c policyFixtureChannel) Start(_ context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
	c.runner.calls++
	c.runner.turns = append(c.runner.turns, turn)
	response := c.runner.response
	if response == "" {
		response = `{"replies":[],"questions":[],"assumptions_changed":[],"review":null,"plan":null,"done":false}`
	}
	return finalTurn([]byte(response)), nil
}

func (policyFixtureChannel) Close(context.Context) error { return nil }

// recordedSteer is a running worker turn that takes every steered input.
type recordedSteer struct {
	mu     sync.Mutex // several messages can come at once
	inputs []string
}

func (r *recordedSteer) Steer(_ context.Context, input string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inputs = append(r.inputs, input)
	return nil
}
