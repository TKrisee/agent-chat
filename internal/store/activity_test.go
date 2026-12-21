package store

import (
	"path/filepath"
	"testing"
)

func TestTransientActivityDoesNotAdvanceChatCursor(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "activity.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	idle, err := s.Snapshot(ctx, OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	first := s.BeginActivity(ShopID, "Shop is reading your request")
	active, err := s.Snapshot(ctx, OperatorID)
	if err != nil || active.Activity[ShopID] != "Shop is reading your request" || active.Seq != idle.Seq {
		t.Fatalf("invalid active snapshot: %+v %v", active.Activity, err)
	}
	first.Update("Shop is preparing")
	first.Clear()
	second := s.BeginActivity(ShopID, "Shop is reading a second request")
	first.Update("stale")
	first.Clear()
	current, err := s.Snapshot(ctx, OperatorID)
	if err != nil || current.Activity[ShopID] != "Shop is reading a second request" {
		t.Fatalf("stale activity changed newer operation: %+v %v", current.Activity, err)
	}
	worker := s.BeginActivity(ShopID, "Worker 1 is testing")
	overlap, err := s.Snapshot(ctx, OperatorID)
	if err != nil || overlap.Activity[ShopID] != "2 operations are running" {
		t.Fatalf("new operation was not aggregated immediately: %+v %v", overlap.Activity, err)
	}
	second.Clear()
	remaining, err := s.Snapshot(ctx, OperatorID)
	if err != nil || remaining.Activity[ShopID] != "Worker 1 is testing" {
		t.Fatalf("completed operation remained visible: %+v %v", remaining.Activity, err)
	}
	worker.Clear()
	clear, err := s.Snapshot(ctx, OperatorID)
	if err != nil || len(clear.Activity) != 0 || clear.Seq != idle.Seq {
		t.Fatalf("idle was not instantaneous: %+v %v", clear.Activity, err)
	}
}
