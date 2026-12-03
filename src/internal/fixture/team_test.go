package fixture

import (
	"agentchat/src/internal/runtimeapi"
	"testing"
)

func TestFixtureTeamAndAggregateCompatibility(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Instructions: "Guide\nRegistered project workers: \n\nEvent: assignment\nBuild the feature"}
	result, err := execute(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Actions) != 2 || result.Actions[0].Type != "create_worker" || result.Actions[1].Type != "queue_work_item" || result.Actions[1].Recipient != result.Actions[0].Title {
		t.Fatalf("new project actions %+v", result.Actions)
	}
	req.Instructions = "Guide\nRegistered project workers: Existing (id)\n\nEvent: assignment\nLegacy task"
	result, err = execute(req)
	if err != nil || len(result.Actions) != 1 || result.Actions[0].Type != "queue_worker" {
		t.Fatalf("legacy assignment %+v %v", result, err)
	}
	req.Instructions = "Guide\n\nEvent: po_followup\nReview the recorded child work item outcomes."
	req.Context = []runtimeapi.Message{{Sender: "service", Text: "Work item outcomes:\nFixture work [completed]: PO reviewed: Completed: Build the feature"}}
	result, err = execute(req)
	if err != nil || len(result.Actions) != 1 || result.Actions[0].Type != "report" || result.Actions[0].Body != "PO reviewed: Completed: Build the feature" {
		t.Fatalf("aggregate %+v %v", result, err)
	}
}

func TestFixtureAssignmentWithRefreshedRoster(t *testing.T) {
	for _, tc := range []struct {
		name, roster string
		want         int
	}{
		{"empty", "none", 2},
		{"existing", `"Fixture-Worker" (fixture-id)`, 1},
		{"fenced existing", "none\nUnavailable for new work: \"Fixture-Worker\" (fixture-id) — uncertain workspace", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := runtimeapi.Request{Role: "po", InitialProjectPlan: true, Instructions: "Guide\nWorkers eligible for new independent assignments at claim: " + tc.roster + "\n\nEvent: assignment\nBuild the feature"}
			result, err := execute(req)
			if err != nil || len(result.Actions) != tc.want {
				t.Fatalf("assignment actions: %+v %v", result.Actions, err)
			}
			work := result.Actions[len(result.Actions)-1]
			if work.Type != "queue_work_item" || work.Body != "Build the feature" || work.Recipient != "Fixture-Worker" {
				t.Fatalf("direct assignment changed: %+v", work)
			}
		})
	}
}
