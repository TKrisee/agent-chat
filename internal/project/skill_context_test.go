package project

import (
	"strings"
	"testing"
)

// The Lead picks skills for others, so it gets every skill with its
// description. A worker gets the path of its picks and nothing it could pick
// from.
func TestLeadGetsTheLibraryAndAWorkerItsPicks(t *testing.T) {
	t.Parallel()
	e, state, _ := checkedDelivery(t)
	ctx := t.Context()
	e.cfg.Skills = seedSkills(t)
	for _, name := range []string{"unity-scenes", "old-way"} {
		if err := e.cfg.Skills.Save(name, "About "+name, "Do it.", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.cfg.Skills.Archive("old-way", true); err != nil {
		t.Fatal(err)
	}
	backend := &policyFixtureRunner{}
	e.cfg.Runner = backend
	guide := func(role string, scope turnScope) string {
		t.Helper()
		channel, err := e.open(ctx, t.TempDir(), role, "", "", false, scope)
		if err != nil {
			t.Fatal(err)
		}
		closeChannel(channel)
		return backend.opens[len(backend.opens)-1].DeveloperInstructions
	}
	if text := guide("lead", turnScope{ProjectID: state.ProjectID}); !strings.Contains(text, "- unity-scenes (learned): About unity-scenes") || strings.Contains(text, "old-way") {
		t.Fatalf("the Lead doesn't have the library's active skills:\n%s", text)
	}
	picks, _ := e.cfg.Skills.Pick([]string{"check-commands", "unity-scenes"})
	text := guide("worker", turnScope{ProjectID: state.ProjectID, Picks: picks})
	picked, own, _ := strings.Cut(text, "Skills for your role")
	if len(picks) != 2 || !strings.Contains(picked, picks[0].Path) || !strings.Contains(picked, picks[1].Path) ||
		!strings.Contains(own, "- tdd: ") || strings.Contains(text, "milestones") || strings.Contains(text, picks[0].Description) {
		t.Fatalf("the worker should get its picks and its role's skills by path:\n%s", text)
	}
}
