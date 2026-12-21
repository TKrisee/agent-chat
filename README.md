# Agent Chat

Agent Chat is a local app for macOS. You describe what you want built in a chat. Codex and Claude agents plan the work, build it in your project folders, check it, and commit it to local Git. One executable serves the browser interface.

## Requirements

- macOS. The packaged release targets Apple silicon.
- Git.
- Codex CLI 0.177.1 or newer on the `PATH` that the app starts with. The app also uses it as the sandbox for checks.
- Claude Code 2.1.248 or newer, if you want Claude agents.
- The toolchains that your projects' checks use, such as Go or Node.js.

Sign in through the CLI of each provider that you use. Agent Chat reports a missing or outdated CLI at startup and in **Settings**. When agent work can't start, the chat still works.

## Build and run

To build Agent Chat, you also need Go 1.25 or newer with cgo, the macOS command-line build tools, Node.js, and npm.

```sh
npm --prefix web ci
make build
./bin/agentchat
```

`make build` embeds the browser interface and uses the exact Git tag when it matches `vMAJOR.MINOR.PATCH`. To set the version explicitly, run `make build VERSION=v1.0.0`. An unversioned build shows "development build" under **Settings** > **About**. It can check for the latest release. It does not show a new-version badge.

These options change how the app starts:

- `--no-browser` prints the one-use launch URL instead of opening a browser.
- `--enable-agent-runs=false` opens the chat without starting agents.
- `--data-dir /absolute/path` keeps a separate local profile.

`make build-service` builds a development binary with a placeholder interface. Agent runs stay off in that binary unless you turn them on with `--enable-agent-runs`.

## Models

**Settings** > **Models & cost** holds the cost profiles. Each profile sets the allowed models, the lead model and its effort, the most effort for parts, and the small-edit model. A project uses the app's profile unless you choose another profile for it. The lead picks the model and effort for each part within the profile.

To keep a project on one provider, give it a profile whose allowed models all come from that provider.

## Skills

To add a skill source, open **Settings** > **Skills**. Paste a repository URL, or a GitHub link to a folder on a branch or a tag. When a link matches both a branch and a tag, Agent Chat asks you which one you mean. Each source lists the folders that it skipped and the reason for each one. When a source update breaks a skill, the app keeps the last good version of that skill.

## MCP servers

To add servers, paste a standard `mcpServers` JSON object in **Settings** > **MCP servers**. Each server needs its own name. Use 1–64 ASCII letters, digits, dashes, or underscores.

- Put the credentials of a command-line server in `env`. Put the credentials of a web server in `headers`.
- Agent Chat keeps these credentials and sign-ins in your system's credential store, such as the macOS Keychain, and never gives them to agents. Where no credential store is available, the app refuses to save secrets.
- After an update, macOS may ask for Keychain access. Choose **Always Allow**. With **Allow**, the app can use the saved secrets until it quits, and macOS may ask again when the app saves a new one, such as a new sign-in or a refreshed token. If you deny access, the affected servers show as locked.
- The first start of a version with the credential store moves existing secrets into it. If that move fails, the affected servers show as locked and keep their old values until a later start moves them.
- A web server with static headers needs HTTPS. Loopback addresses such as `127.0.0.1` and `[::1]` are the exception.
- A web server without credentials can use plain HTTP.
- For a web server without static headers, use **Check sign-in** to discover how it authenticates. When the app recognizes OAuth, it shows **Sign in**. OAuth requires a public HTTPS server that supports discovery and client registration. Agent Chat calls the server for agents.
- GitHub's MCP server (`https://api.githubcopilot.com/mcp/`) does not currently advertise dynamic client registration. Agent Chat uses its [Agent Chat Orchestrator MCP GitHub App](https://github.com/apps/agent-chat-orchestrator-mcp) to sign in. Click **Check sign-in** or **Sign in**, then enter the code on GitHub. Use **Choose repos** to install the GitHub App on your account or organization and select repositories. Private repository access requires both you and the GitHub App to have access. The GitHub App has read-only Contents permission. Public repository information follows GitHub's public access rules.

A new server starts switched off in every project. In a project's settings, switch the server on for the lead, the workers, or both. That approves all of the server's tools for that role.

Before you switch a server on, know what it can reach:

- A command-line server runs with your normal permissions in the lead's project folder or in the worker's checkout. It can write outside that folder.
- The tools of a web server can change data in that external service.

When you change a server's command, arguments, or URL, the app switches the server off in every project. Check the new target before you switch it on again.

## Checks outside the sandbox

Each project has a **Run checks outside the sandbox** switch, which is off by default. When the switch is on, the project's planned check commands run with your account's normal access. Check code can then read and change files outside the checkout. Some tools also leave helper processes running after a check ends.

Worker shell commands and dependency preparation stay in the sandbox. This switch applies only to the project where you enable it. Only you can turn it on in that project's settings. **Use my home folder** is a separate switch.
