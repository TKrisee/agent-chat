---
name: check-commands
description: "Apply when writing a part's check command. One shell command, exit 0 = pass, no outside service, can actually fail."
---

# Check commands

- **A check is one shell command run in the worktree root. Exit 0 = pass.** The app runs it itself, and its result is what counts.
- **Prefer one direct test command** when its exit status proves the requirement, such as `go test ./...` or `go test -run '^TestInvoice$' ./internal/invoice`. Use a shell wrapper only when it checks an additional requirement.
- **Give temporary files an explicit path.** On macOS, bare `mktemp -d` and `mktemp -t` can choose a system directory outside the check sandbox. If you need a scratch directory, use `mktemp -d "${TMPDIR:?}/slop-machine-check.XXXXXX"` and clean it up. In Go tests, use `t.TempDir()`.
- **Checks have network access, but don't depend on an outside service.** When it is down or slow, the check fails for a reason the part didn't cause. Test in-process where you can: HTTP handlers through the framework's test client; static app logic in plain modules with the built-in Node runner; DOM dependencies only when required and approved. If the check must start a server, bind it to a free port on `127.0.0.1` and stop it before the command ends.
- **For CLIs, run the binary on a fixture and compare the output:** `go run ./cmd/invoice testdata/toggl.csv out.pdf && test -s out.pdf`, or a golden-file test.
- **Packages are never installed inside a check.** The part's worker installs them in its folder before it runs the check.
- **An integration part's check runs the full suite plus the build** (`npm test && npm run build`, `go vet ./... && go test ./... && go build ./...`).
- **Pick a timeout that fits:** most part checks are 60–300 s.

## Never
- A check that can't fail: `true`, `echo ok`, `ls`, `exit 0`, a test file with no assertions.
- A check that needs an outside service, a browser window, a GPU, the operator's accounts or files outside the worktree.
- A check that passes because the test was skipped or deleted.

- A check must execute user-visible behavior and assert the resulting output or state. Never use grep against source code or a syntax-only check as proof of behavior.
- For static sites and simple local apps, start with plain HTML/CSS and an ordinary JS module tested with the built-in Node runner (`node --test`). Add a dependency only when the requirement needs it.
