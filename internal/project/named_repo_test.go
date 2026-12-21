package project

import (
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestNamedRepositoryScopeUsesExactExplicitTarget(t *testing.T) {
	tests := map[string][]string{
		`Work in "/private/tmp/target repo"` + "\nAdd the feature.":             {"/private/tmp/target repo"},
		`In "/private/tmp/target repo", add a flag.`:                            {"/private/tmp/target repo"},
		"Add a flag in /private/tmp/target":                                     {"/private/tmp/target"},
		"Work in /private/tmp/target\nUse /private/tmp/example as a reference.": {"/private/tmp/target"},
		"Create a fresh project; /private/tmp/example is reference only.":       {},
		"Do not work in /private/tmp/example":                                   {},
		"Inspect /private/tmp/example and report what you find.":                {},
		"In /private/tmp/example, review the formatting.":                       {},
	}
	for text, want := range tests {
		if got := namedPaths(text); !slices.Equal(got, want) {
			t.Errorf("%q scoped %q; want %q", text, got, want)
		}
	}
	target := []namedRepository{{path: "/private/tmp/target", repo: workspace.Project{CommonDir: "/private/tmp/target/.git"}}}
	if err := validateIntakeTarget(intake{Route: "new"}, nil, target, "Work in /private/tmp/target"); err == nil {
		t.Fatal("model omission silently redirected requested repository work")
	}
	if err := validateIntakeTarget(intake{Route: "new"}, nil, nil, "Create a fresh app; /tmp/other is reference only."); err != nil {
		t.Fatalf("incidental reference blocked fresh work: %v", err)
	}
	if err := validateIntakeTarget(intake{Route: "new"}, nil, nil, "Fix the current repo."); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("no-target request did not ask a concise clarification: %v", err)
	}
	overlap := "/private/tmp/target/subdirectory"
	if err := validateIntakeTarget(intake{Route: "new", Folder: &overlap}, nil, target, "Work in /private/tmp/target"); err == nil {
		t.Fatal("model-selected child path was accepted")
	}
}

func TestNamedRepositoryAliasesUseOwnedCanonicalIdentity(t *testing.T) {
	engine := &Engine{}
	existing := &projectState{
		ProjectID: "project", RequesterID: "operator", Repository: workspace.Project{
			Folder: "/tmp/primary", CommonDir: "/tmp/primary/.git", CommonIdentity: "7:1",
		},
	}
	states := map[string]*projectState{"channel": existing}
	alias := workspace.Project{Folder: "/tmp/other-checkout", CommonDir: "/tmp/primary/.git", CommonIdentity: "7:1"}
	if got, err := engine.sameRepository(states, alias, "operator"); err != nil || got != existing {
		t.Fatalf("alias did not reuse authorized project: %+v %v", got, err)
	}
	alias.CommonIdentity = "7:2"
	if got, err := engine.sameRepository(states, alias, "operator"); err == nil || got != nil {
		t.Fatal("replaced common directory reused original ownership")
	}
}
