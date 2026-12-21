package runner

import (
	"strings"
	"time"
)

// PlannedCheck is the exact authorized command and finite budget for this turn.
type PlannedCheck struct {
	Command string
	Timeout time.Duration
}

type checkWindow struct {
	command, item string
	timeout       time.Duration
	until         time.Time
}

func newCheckWindow(session SessionOptions, planned *PlannedCheck) checkWindow {
	if planned == nil || session.Role != "worker" || session.WritableRoot == "" || session.NoTools ||
		strings.TrimSpace(planned.Command) == "" || planned.Timeout < 10*time.Second || planned.Timeout > time.Hour {
		return checkWindow{}
	}
	return checkWindow{command: planned.Command, timeout: planned.Timeout}
}

func (w *checkWindow) observe(item string, completed bool, event *CommandObservation) bool {
	if completed {
		if item == "" || item != w.item {
			return false
		}
		w.until = time.Time{}
		return true
	}
	// Do not renew a check budget on repeated or parallel starts.
	if w.timeout == 0 || w.item != "" || item == "" || event == nil || event.Phase != "started" || event.Command != w.command {
		return false
	}
	w.item = item
	w.until = time.Now().Add(w.timeout + 10*time.Second)
	return true
}

func (w checkWindow) idleDeadline(defaultDeadline time.Time) time.Time {
	if w.until.After(defaultDeadline) {
		return w.until
	}
	return defaultDeadline
}
