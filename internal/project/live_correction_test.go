package project

import (
	"testing"
)

func TestLiveCorrectionAcceptsOnlyScopedAssignments(t *testing.T) {
	live := []partSpec{{ID: "p-widget"}, {ID: "p-menu"}}
	valid := liveCorrectionAssignment{PartID: "p-widget", Instruction: "Keep the existing widget and use its new ordering.", KeepEdits: true,
		Check: &checkSpec{Command: "go test ./...", Timeout: 30}}
	tests := []struct {
		name, route string
		assignments []liveCorrectionAssignment
		want        bool
	}{
		{"two live parts", "steer", []liveCorrectionAssignment{valid, {PartID: "p-menu", Instruction: "Keep the existing accessible menu."}}, true},
		{"active scoped update", "steer", []liveCorrectionAssignment{valid}, true},
		{"duplicate", "steer", []liveCorrectionAssignment{valid, valid}, false},
		{"unknown", "steer", []liveCorrectionAssignment{{PartID: "p-finished", Instruction: "Change it"}}, false},
		{"unsafe check", "steer", []liveCorrectionAssignment{{PartID: "p-widget", Instruction: "Change it", Check: &checkSpec{Command: "go test ./...; true", Timeout: 30}}}, false},
		{"normal lead question", "question", nil, true},
		{"fallback cannot contain steer", "new_scope", []liveCorrectionAssignment{valid}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLiveCorrection(liveCorrection{Route: tc.route, Assignments: tc.assignments}, live)
			if (err == nil) != tc.want {
				t.Fatalf("validation error = %v, want acceptance %t", err, tc.want)
			}
		})
	}
}
