package skills

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/TKrisee/agent-chat/seed"
)

const originalMilestones = "---\n" +
	"name: milestones\n" +
	"description: \"Apply when splitting a request into MVP milestones or planning the next milestone's parts. M1 runs early and shows the core loop; every milestone ends in something the operator can run.\"\n" +
	"---\n" +
	"\n" +
	"# Milestones\n" +
	"\n" +
	"- **M1 is the smallest thing the operator can run and judge the direction from.** Aim for roughly the first half hour of agent work, and make it show the core loop (the thing the product is for), not scaffolding.\n" +
	"- **Every milestone ends runnable.** Each adds to a working product, and `try_it` says exactly how to try it: the command, the URL, what to click, what they should see.\n" +
	"- **Vertical slices, not layers.** \"Add a recipe and see it in the list\" beats \"database layer\", then \"API\", then \"UI\".\n" +
	"- **Risky unknowns go early.** If the whole idea depends on something uncertain (a file format, an API's limits, offline behaviour), prove it in M1 or M2.\n" +
	"- **Typically 3–6 milestones.** More means the milestones are too small; fewer than 3 usually means M1 is too big.\n" +
	"\n" +
	"## Parts inside a milestone\n" +
	"- Parts run in parallel in separate worktrees, so make them independent: different files or modules wherever possible. Use `depends_on` only when a part truly needs another's merged code.\n" +
	"- When parts would edit the same registry, route table or configuration, give each part a separate file and assign one part to wire them together.\n" +
	"- Each part has one goal, its requirement ids and a check that can fail (see `check-commands`).\n" +
	"- Every requirement of the milestone is covered by at least one part.\n" +
	"- Give a part `narrow: true` only when it's a few lines that the lead can do itself faster than starting a worker.\n" +
	"- Name at most 3 skills per part, from the shortlist or the index.\n" +
	"\n" +
	"## Don't\n" +
	"- Don't plan a milestone whose only result is internal (\"set up the project\", \"refactor\").\n" +
	"- Don't ask the operator technical questions (stack, libraries, storage). Choose a sensible default and record it as an assumption.\n"

func TestMilestonesSeedUpgradesOnlyUntamperedCopy(t *testing.T) {
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	shippedMilestones := strings.NewReplacer(
		"- **M1 is the smallest thing the operator can run and judge the direction from.** Aim for roughly the first half hour of agent work, and make it show the core loop (the thing the product is for), not scaffolding.",
		"- **Default to one milestone for one complete runnable deliverable.** Cover all required behavior in that milestone, including the requested edge cases. Use parts to split independently verifiable work without deferring requirements.",
		"- **Typically 3–6 milestones.** More means the milestones are too small; fewer than 3 usually means M1 is too big.",
		"- **Add milestones for substantial independent increments or when requested.** Honor the operator’s explicit milestone boundaries and keep later requirements in the roadmap. Deliver a runnable increment at each boundary.",
	).Replace(originalMilestones)
	for _, version := range []struct{ name, body string }{{"original", originalMilestones}, {"d18e14a", shippedMilestones}} {
		for _, modified := range []bool{false, true} {
			name := "original"
			if modified {
				name = "locally edited"
			}
			t.Run(version.name+"/"+name, func(t *testing.T) {
				old := testLibrary(t, fstest.MapFS{"milestones/SKILL.md": {Data: []byte(version.body)}})
				id := stableID("seed", "milestones")
				before, _, err := old.db.ExportSkill(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				prior := old.entry(before).Path
				expectedPrior := version.body
				if modified {
					expectedPrior += "\nLocal note.\n"
					if err := os.WriteFile(prior, []byte(expectedPrior), 0600); err != nil {
						t.Fatal(err)
					}
				}
				next, err := Open(t.Context(), filepath.Dir(old.root), old.db, embedded)
				if err != nil {
					t.Fatal(err)
				}
				after, _, err := next.db.ExportSkill(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				if (before.Version == after.Version) != modified {
					t.Fatalf("unexpected selected version %s", after.Version)
				}
				preserved, err := os.ReadFile(prior)
				if err != nil || string(preserved) != expectedPrior {
					t.Fatal("prior version was modified", err)
				}
			})
		}
	}
}
