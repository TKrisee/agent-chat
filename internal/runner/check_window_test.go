package runner

import (
	"testing"
	"time"
)

func TestPlannedCheckExtendsOnlyMatchingForegroundItem(t *testing.T) {
	base := time.Now().Add(5 * time.Minute)
	plan := &PlannedCheck{Command: "go test ./...", Timeout: 12 * time.Minute}
	worker := SessionOptions{Role: "worker", WritableRoot: t.TempDir()}
	window := newCheckWindow(worker, plan)
	exact := &CommandObservation{Phase: "started", Command: plan.Command}
	if window.observe("different", false, &CommandObservation{Phase: "started", Command: "go test ./elsewhere"}) ||
		!window.idleDeadline(base).Equal(base) {
		t.Fatal("unrelated shell granted more time")
	}
	if !window.observe("matched", false, exact) {
		t.Fatal("exact check not recognized")
	}
	extended := window.idleDeadline(base)
	if extended.Before(base.Add(7 * time.Minute)) {
		t.Fatal("12-minute check still constrained by default idle")
	}
	if window.observe("matched", false, exact) || window.observe("unrelated", true, nil) || !window.idleDeadline(base).Equal(extended) {
		t.Fatal("duplicate start or foreign completion changed the grant")
	}
	if !window.observe("matched", true, nil) || !window.idleDeadline(base).Equal(base) {
		t.Fatal("command completion did not restore default")
	}
	readOnly := newCheckWindow(SessionOptions{Role: "worker"}, plan)
	if readOnly.observe("matched", false, exact) {
		t.Fatal("scope missing but time was extended")
	}
}
