---
name: check-commands
description: "Apply when writing a part's or milestone's check command. One shell command, exit 0 = pass, offline, can actually fail."
---

# Check commands

- **A check is one shell command run in the worktree root. Exit 0 = pass.** The app runs it itself, and its result is what counts.
- **Prefer one direct test command** when its exit status proves the requirement, such as `go test ./...` or `go test -run '^TestInvoice$' ./internal/invoice`. Use a shell wrapper only when it checks an additional requirement.
- **Give temporary files an explicit path.** On macOS, bare `mktemp -d` and `mktemp -t` can choose a system directory outside the check sandbox. If you need a scratch directory, use `mktemp -d "${TMPDIR:?}/agentchat-check.XXXXXX"` and clean it up. In Go tests, use `t.TempDir()`.
- **Checks run offline.** The sandbox denies all network, loopback included. So there's no `curl` against a running server and no starting a dev server. Test in-process instead: HTTP handlers through the framework's test client; test static app logic in plain modules with the built-in Node runner; use DOM dependencies only when required and approved.
- **For CLIs, run the binary on a fixture and compare the output:** `go run ./cmd/invoice testdata/toggl.csv out.pdf && test -s out.pdf`, or a golden-file test.
- **Dependencies are never installed inside a check.** The app installs them through the part's `prepare` recipe id, before the check runs.
- **The milestone check runs the full suite plus the build** (`npm test && npm run build`, `go vet ./... && go test ./... && go build ./...`).
- **Pick a timeout that fits:** most part checks are 60–300 s.

## Never
- A check that can't fail: `true`, `echo ok`, `ls`, `exit 0`, a test file with no assertions.
- A check that needs the network, a browser window, a GPU, the operator's accounts or files outside the worktree.
- A check that passes because the test was skipped or deleted.

- A check must execute user-visible behavior and assert the resulting output or state. Never use grep against source code or a syntax-only check as proof of behavior.
- For static sites and simple local apps, start with plain HTML/CSS and an ordinary JS module tested with the built-in Node runner (`node --test`). Add a dependency only when the requirement needs it and an approved app recipe can prepare it.
- If an app preparation recipe fails, inspect the reported reason and revise the plan or replace the dependency while preserving the promised behavior. Ask only when the operator must decide about access, money, or scope.
