package project

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestMentionedPathsFindVerbatimPathsOnABoundary(t *testing.T) {
	tests := map[string][][]string{
		"In my Unity project at /tmp/game: make damage ignore negatives.": {{"/tmp/game:", "/tmp/game"}},
		"Fix the parser (/tmp/lib) and add a test.":                       {{"/tmp/lib)", "/tmp/lib"}},
		`Change "/tmp/with space/app" so it starts faster.`:               {{"/tmp/with space/app"}},
		"See https://example.com/a/b and C:/x, nothing else.":             nil,
		"Do not touch /tmp/other while you fix this.":                     nil,
		"Use /tmp/example as a reference only.":                           nil,
		"Work in /tmp/a\nand compare with /tmp/b":                         {{"/tmp/a"}, {"/tmp/b"}},
	}
	for text, want := range tests {
		if got := mentionedPaths(text); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Errorf("%q found %q; want %q", text, got, want)
		}
	}
}

func TestScopedPathIgnoresSentencePunctuation(t *testing.T) {
	for text, want := range map[string]string{
		"Work in /tmp/game.":   "/tmp/game",
		"Work in /tmp/game:":   "/tmp/game",
		`Work in "/tmp/game:"`: "/tmp/game:",
	} {
		if got := namedPaths(text); !slices.Equal(got, []string{want}) {
			t.Errorf("%q scoped %q; want %q", text, got, want)
		}
	}
}

func TestIntakeOffersOneVerbatimRepositoryWithoutForcingIt(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "game")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	manager, err := workspace.New(filepath.Join(root, "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	engine := &Engine{cfg: Config{Workspaces: manager}}
	text := "In my Unity project at " + repo + ": Health.Damage must ignore negative amounts."
	repos, err := engine.inspectNamed(context.Background(), text)
	if err != nil || len(repos) != 1 || !repos[0].mentioned || repos[0].path != repo {
		t.Fatalf("verbatim repository was not offered: %+v %v", repos, err)
	}
	if err := validateIntakeTarget(intake{Route: "new", Folder: &repo}, nil, repos, text); err != nil {
		t.Fatalf("intake could not select the mentioned repository: %v", err)
	}
	if err := validateIntakeTarget(intake{Route: "new"}, nil, repos, text); err != nil {
		t.Fatalf("a mention forced the repository on a fresh project: %v", err)
	}
	other := filepath.Join(root, "other")
	if err := validateIntakeTarget(intake{Route: "new", Folder: &other}, nil, repos, text); err == nil {
		t.Fatal("intake selected a folder the operator never wrote")
	}
	for _, restricted := range []string{
		"My project is at " + repo + ".\nReference only, do not edit.",
		"Reference only.\nMy project is at " + repo + ".",
	} {
		offered, err := engine.inspectNamed(t.Context(), restricted)
		if err != nil || len(offered) != 0 {
			t.Fatalf("reference-only repository was offered: %+v %v", offered, err)
		}
		if err := validateIntakeTarget(intake{Route: "new", Folder: &repo}, nil, offered, restricted); err == nil {
			t.Fatal("intake accepted a referenced repository as a work target")
		}
	}
	explicit := "Work in " + repo + ".\nDo not change the test fixtures."
	offered, err := engine.inspectNamed(t.Context(), explicit)
	if err != nil || len(offered) != 1 || offered[0].mentioned || offered[0].path != repo {
		t.Fatalf("explicit work target was lost: %+v %v", offered, err)
	}
	two := text + " Compare with " + root + "."
	if repos, err := engine.inspectNamed(context.Background(), two); err != nil || len(repos) != 1 {
		t.Fatalf("a non-repository mention changed the offer: %+v %v", repos, err)
	}
}
