package project

import (
	"context"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/workspace"
)

func TestWaveCancellationDrainsActivePreparation(t *testing.T) {
	t.Parallel()
	e, state, _ := checkedDelivery(t)
	state.Delivery = nil
	state.Attempts = map[string]workspace.Worktree{}
	e.cfg.WorkerLimit, e.slots = 1, make(chan struct{}, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	e.cfg.AdmitWork = func(string) error {
		close(entered)
		<-release
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_ = e.runParts(ctx, state, "")
	}()
	select {
	case <-entered:
	case <-time.After(patience):
		t.Fatal("preparation did not start")
	}
	cancel()
	select {
	case <-finished:
		t.Fatal("wave returned while checkout preparation was still active")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-finished:
	case <-time.After(patience):
		t.Fatal("wave did not settle once preparation returned")
	}
}
