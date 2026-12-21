---
name: milestones
description: "Apply when splitting a request into MVP milestones or planning the next milestone's parts. M1 runs early and shows the core loop; every milestone ends in something the operator can run."
---

# Milestones

- **One milestone for a small, fully specified deliverable.** If the complete runnable result fits in roughly five parts or fewer, cover all stated behavior and edge cases in one milestone. Use independent parts where useful.
- **For larger or open-ended work, show the core loop early.** M1 is the earliest presentable increment the operator can try. Follow it with runnable vertical increments, often 3–6 milestones overall when the scope warrants them. Keep later requirements in the roadmap.
- **Every milestone ends runnable.** Each adds to a working product, and `try_it` says exactly how to try it: the command, the URL, what to click, what they should see.
- **Vertical slices, not layers.** "Add a recipe and see it in the list" beats "database layer", then "API", then "UI".
- **Risky unknowns go early.** If the whole idea depends on something uncertain (a file format, an API's limits, offline behaviour), prove it in M1 or M2.
- **Explicit stages take priority.** Honor the operator’s stages and milestone count when specified.

## Parts inside a milestone
- Parts run in parallel in separate worktrees, so make them independent: different files or modules wherever possible. Use `depends_on` only when a part truly needs another's merged code.
- When parts would edit the same registry, route table or configuration, give each part a separate file and assign one part to wire them together.
- Each part has one goal, its requirement ids and a check that can fail (see `check-commands`).
- Every requirement of the milestone is covered by at least one part.
- Give a part `narrow: true` only when it's a few lines that the lead can do itself faster than starting a worker.
- Name at most 3 skills per part, from the shortlist or the index.

## Don't
- Don't plan a milestone whose only result is internal ("set up the project", "refactor").
- Don't ask the operator technical questions (stack, libraries, storage). Choose a sensible default and record it as an assumption.
