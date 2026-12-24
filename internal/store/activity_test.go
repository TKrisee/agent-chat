package store

import (
	"testing"
)

func TestTransientActivityDoesNotAdvanceChatCursor(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	idle, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first := s.BeginActivity("Shop is reading your request", ShopID)
	active, err := s.Snapshot(ctx)
	if err != nil || active.Activity[ShopID].Text != "Shop is reading your request" || active.Seq != idle.Seq {
		t.Fatalf("invalid active snapshot: %+v %v", active.Activity, err)
	}
	first.Update("Shop is preparing")
	first.Clear()
	second := s.BeginActivity("Shop is reading a second request", ShopID)
	first.Update("stale")
	first.Clear()
	current, err := s.Snapshot(ctx)
	if err != nil || current.Activity[ShopID].Text != "Shop is reading a second request" {
		t.Fatalf("stale activity changed newer operation: %+v %v", current.Activity, err)
	}
	worker := s.BeginActivity("Worker 1 is testing", ShopID)
	overlap, err := s.Snapshot(ctx)
	if err != nil || overlap.Activity[ShopID].Text != "Shop is reading a second request" || overlap.Activity[ShopID].Others != 1 {
		t.Fatalf("new operation was not aggregated immediately: %+v %v", overlap.Activity, err)
	}
	second.Clear()
	remaining, err := s.Snapshot(ctx)
	if err != nil || remaining.Activity[ShopID].Text != "Worker 1 is testing" {
		t.Fatalf("completed operation remained visible: %+v %v", remaining.Activity, err)
	}
	worker.Clear()
	clear, err := s.Snapshot(ctx)
	if err != nil || len(clear.Activity) != 0 || clear.Seq != idle.Seq {
		t.Fatalf("idle was not instantaneous: %+v %v", clear.Activity, err)
	}
}

// The line shows the step that has run longest, and since when. A short step
// beside it changes nothing.
func TestActivityShowsTheLongestStep(t *testing.T) {
	s := newStore(t)
	work := s.BeginActivity("Worker 1 is working on the part", ShopID)
	defer work.Clear()
	command := work.Step("Worker 1: Playing the second level")
	began := work.line().Since
	reading := work.Step("Worker 1 is reading files")
	reading()
	if line := work.line(); line.Text != "Worker 1: Playing the second level" || !line.Since.Equal(began) || began.IsZero() {
		t.Fatalf("a short step hid the long one: %+v", line)
	}
	command()
	if line := work.line(); line.Text != "Worker 1 is working on the part" || line.Since.Before(began) {
		t.Fatalf("a finished step still shows: %+v", line)
	}
}
