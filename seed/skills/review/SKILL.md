---
name: review
description: "Apply when reviewing a finished milestone. Judge against the milestone's requirements using the app's check results and the diff; accept unless something required is missing or visibly broken."
---

# Milestone review

You get the read-only candidate tree, each part's results, the check outputs and what the Reviewer found when it tried the parts. **Don't do that work again:** the checks have run, and what the Reviewer named and the worker fixed is settled.

1. Go through the milestone's requirement ids one by one. For each, name the part that meets it. Look in the candidate tree where the results don't show it.
2. Decide about everything the Reviewer left open, and look yourself at a part it couldn't try.
3. Look at what only shows once the parts are together: how they are wired, and anything risky, such as deleted or skipped tests, weakened checks, secrets, or files outside the project's purpose.

## Verdict
- **accept** unless a requirement is unmet, or the product is visibly broken for the operator's `try_it` path.
- **rework** names exactly what's missing, as new parts in the same milestone. Each rework part has a check that would have caught it.
- **Style nits, refactors and nice-to-haves never cause a rework.** They go into the next milestone's parts.

## The summary the operator sees (`summary_md`)

Say what the operator can do now. Put hashes, paths and commands in Details.
- 2–5 lines: what now works, how to try it, and any assumption the operator might want to change.
- No praise, and no restating the plan.
