---
name: merge-conflicts
description: "Apply when the app hands you conflicted files from integrating two parts. Keep both intents, edit only the conflicted files, and let the app finish the integration."
---

# Resolving merge conflicts

The app started the integration and gives you only the conflicted files, with both sides. **Git operations stay with the app:** don't run `git add`, `commit`, `rebase`, `merge`, `checkout` or `reset`.

- **Keep both intents.** Each side was a part with its own goal; the result must meet both.
- **Lists, registrations, routes, imports, config entries, dependency manifests: take the union** (sorted or grouped the way the file already is). Lockfiles: keep the manifest union and say so in `summary`; the next worker's install regenerates the lock.
- **When the two sides disagree on behaviour, follow the newer plan revision** (the part with the higher revision) and say so in `summary`.
- Remove every conflict marker. Make the file compile on its own terms, but edit only the conflicted files.
- The app stages the files, completes the integration and runs the checks. A failure comes back to you.
