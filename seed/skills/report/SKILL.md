---
name: report
description: "Apply when ending a worker turn. The summary says what changed, where and why, and how to continue; status is done, needs_prepare or blocked."
---

# Reporting a part

- **`summary`, in 1–5 sentences: what changed, in which files, and why.** Mention anything you changed outside the part's scope and the reason. If an approach failed in a non-obvious way, say what and why, so a fresh attempt doesn't repeat it, and name the next action if work remains.
- **Never claim tests pass.** The app runs the check and knows. Say what you ran while building only if it helps the reader.
- **`status`:**
  - `done`: the part is implemented. If you changed dependency manifests, also set `prepare` to the recipe id so the app installs them before the check.
  - `needs_prepare`: you changed a manifest and need the dependencies installed before you can continue. Set `prepare`; the same session continues afterwards.
  - `blocked`: only when the part can't be done as specified. Use `blocker.kind`: `plan_wrong` (the plan's assumption is false), `missing_dependency` (no recipe can provide it), `needs_access` (credentials, an account, hardware), `impossible`. `detail` says what you found and what would unblock it.
- **`attachments`:** output files worth showing the operator (a generated PDF, a screenshot, a sample export), as paths relative to the worktree. Otherwise leave it empty.
- Don't use `blocked` for things you can decide yourself. Decide, and state the assumption in `summary`.
