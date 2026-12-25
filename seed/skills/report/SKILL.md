---
name: report
description: "Apply when ending a worker turn. The summary says what changed, where and why, and how to continue; status is done or blocked."
---

# Reporting a part

- **`summary`, in 1–5 sentences: what changed, in which files, and why.** Mention anything you changed outside the part's scope and the reason. If an approach failed in a non-obvious way, say what and why, so a fresh attempt doesn't repeat it, and name the next action if work remains.
- **Never claim tests pass.** The app runs the check and knows. Say what you ran while building only if it helps the reader.
- **`status`:**
  - `done`: the part is implemented.
  - `blocked`: only when the part can't be done as specified, or can't go on before someone has answered you. Then `blocker.detail` says what you asked and whom. Otherwise it says what you found (a false plan assumption, a package that can't be installed here, missing credentials, an account or hardware, or why it is impossible) and what would unblock it.
- **`attachments`:** output files worth showing the operator (a generated PDF, a screenshot, a sample export), as paths relative to the worktree. Otherwise leave it empty.
- Don't use `blocked` for things you can decide yourself. Decide, and state the assumption in `summary`.
