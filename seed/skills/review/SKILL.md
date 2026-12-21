---
name: review
description: "Apply when reviewing a finished milestone. Judge against the milestone's requirements using the app's check results and the diff; accept unless something required is missing or visibly broken."
---

# Milestone review

You get the saved full diff (base → candidate), the read-only candidate tree, each part's results and the check outputs. The milestone check has already run: **don't re-run the suite by hand.**

1. Go through the milestone's requirement ids one by one. For each, find where the diff meets it, and say so briefly.
2. Read the parts of the diff that matter for those requirements, plus anything that looks risky: deleted tests, skipped tests, checks weakened, secrets, files outside the project's purpose.
3. Open the candidate tree only when the diff isn't enough (to see how something is wired).

## Verdict
- **accept** unless a requirement is unmet, or the product is visibly broken for the operator's `try_it` path.
- **rework** names exactly what's missing, as new parts in the same milestone. Each rework part has a check that would have caught it.
- **Style nits, refactors and nice-to-haves never cause a rework.** They go into the next milestone's parts.

## The summary the operator sees (`summary_md`)

Say what the operator can do now. Put hashes, paths and commands in Details.
- 2–5 lines: what now works, how to try it, and any assumption the operator might want to change.
- No praise, and no restating the plan.
