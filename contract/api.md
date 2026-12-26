# Engine and UI contract

Slop Machine serves the UI and this API on IPv4 loopback. The handlers are in `internal/server`. The TypeScript wire types and client calls are in `web/src/contract.ts` and `web/src/http-engine.ts`. IDs are opaque strings. The local operator ID is `operator`. The Shop channel ID is `shop`; a part's thread channel ID is `thread:<partId>`.

## Rules for every route

- Requests must use the app's own host. Writes need `Origin: http://<host>`.
- JSON bodies need `Content-Type: application/json` (otherwise `415`), are at most 64 KiB, and must not contain unknown fields.
- Errors are `{ok:false, error}` with a plain-language message. Invalid input is `400`, a missing record `404`, an unsupported request `422`, anything else `500`.
- Unknown `/api` paths return `404` "Endpoint is not available".
- Responses carry `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff` and `Cross-Origin-Resource-Policy: same-origin`. The UI's assets also carry a Content Security Policy.

## Session

The launch link carries a one-time token in the `#t=` fragment. The app opens it in the browser, or prints it at start with `--no-browser`; a second start never receives it. The client sends it as `Authorization: Bearer <token>` to `POST /api/session` and removes the fragment. A token is single-use and valid for 2 minutes. The response is `{ok:true}` and sets the HttpOnly, SameSite=Strict cookie `agentchat_session` with `Path=/api`. A browser session lasts 24 hours. Every route below needs it, except `/api/session`, `/api/mcp/proxy` and `/api/mcp/oauth/callback`.

## Snapshot and events

`GET /api/snapshot` returns a `Snapshot`: `seq`, `me`, `projects`, `channels`, `messages` (by channel), `parts`, `milestones`, `members`, `inbox`, `usage`, `settings`, `activity` (per channel, what is being done there: `{text, since?, others?}`), `reactions` (up to six of the operator's own emojis, most used first), `agentRuns` and `agentProblem`.

`GET /api/events?since=<seq>` streams server-sent events. A reconnect uses `Last-Event-ID` when present. The stream starts with `: connected`, an activity reset and one `usage` event. Sequenced events carry `id: <seq>`; apply them in order and ignore duplicates. A `keepalive` event comes every 15 seconds with the current usage: a client that hears nothing for longer has lost the connection, also when its browser doesn't say so, and connects again. `resync` means the cursor is ahead or has a gap: load a new snapshot.

| Event | Data | Sequenced |
| --- | --- | --- |
| `message.created`, `message.updated` | `Message` | yes |
| `project.updated` | `Project`, with its live `launch` | yes |
| `channel.updated` | `Channel` | yes |
| `part.updated` | `Part` | yes |
| `milestone.updated` | `Milestone` | yes |
| `member.updated` | `Member` | yes |
| `inbox.updated` | `InboxItem` | yes |
| `settings.updated` | `Settings`, with live runtime fields | yes |
| `resync` | `{}` | yes (also sent when a project is removed) |
| `activity` | `{channelId, text, since?, others?}`: `since` is when that began, and `others` how many more are at work there; an empty `text` clears it | no |
| `usage` | `{usage: ProviderUsage[]}` | no |

## Messages and chat

| Route | Request | Response |
| --- | --- | --- |
| `GET /api/messages` | `channel`, optional `before` (exclusive seq), `limit` 1–200 (default 200), `threadOf`, `pinned=1` | `{messages}`, oldest first |
| `GET /api/search` | `q` (up to 200 characters), optional `projectId`, `before`, `limit` (default 50) | `{hits: SearchHit[], nextBefore?}`. `#12` finds the message with that number first, as `named`, or the question when that message is a pressed answer |
| `POST /api/send` | `SendCommand`: `clientId`, `channelId`, `text`, `ping`, `attachmentIds` (up to 10), optional `replyTo`, `targetMemberId`, `skill` | `{ok, message}` |
| `POST /api/answer` | `messageId`, `clientId`, and `text` or `optionId`. A folder chosen for a card is `optionId: "folder"` with its path as `text` | `{ok, message}` |
| `POST /api/control` | `projectId`, `clientId`, `action`: `stop`, `pause` or `resume`. The text of a sent message never controls a project. | `{ok, message}` |
| `POST /api/edit` | `messageId`, `text` | `{ok, message}` |
| `POST /api/delete` | `messageId` | `{ok, message}` |
| `POST /api/react` | `messageId`, `emoji` (up to 64 bytes, no spaces), `on` | `{ok, message}` |
| `POST /api/pin` | `messageId`, `on` | `{ok, message}` |
| `POST /api/unread` | `messageId` | `{ok, channel}` |
| `POST /api/debug` | any object | `{}`. Only in a debug build: the page's report for the log |
| `POST /api/read` | `channelId`, `seq` | `{ok, channel}` |
| `POST /api/inbox` | `id` | `{ok, item}` |

- A send retry with the same `clientId` returns the saved message. A message needs text, a skill, or an attachment. Messages go to the Shop or a project channel. With `threadOf`, `GET /api/messages` on a project channel returns the part's thread together with what the chat says to and from its worker.
- `targetMemberId` names the agent a message is for, on the operator's messages and the agents' own. An untagged message of the operator is for the lead; an agent's is for the operator. `waiting` is true on the operator's message until an agent has handled it, and on a press of Stop, Pause, Resume or Remove until the app has.
- `skill` sends a library skill as `/skill`; `text` is what follows it. It goes to the tagged agent, else the lead. In the Shop it goes with the request.
- `reactions` on a message lists `{emoji, by?}`: `by` is the name of the agent that reacted, and without it the reaction is the operator's. `POST /api/react` changes only the operator's. One that is put on, not taken off, also goes to the message's author and the lead while they work.
- Only the operator's own messages can be edited or deleted. `edited.consumedBefore` says an agent had already read the old text.
- An answer to a question with a `permission` must use `optionId` (`allow_permission` or `decline_permission`). Typed text there returns `400` "Press Allow or Deny on this card. To say something about it, write in the chat." Any other question takes an `optionId` or `text`.
- A start card's option is `start`. `folder`, with the path of a new folder as `text`, moves a project the app created there. A correction is an ordinary message in the chat.
- A Shop question with `folderPicker: true` takes the answer in any words as `text`, or a folder chosen with `GET /api/folders`.

## Folder browser

`GET /api/folders?path=<path>` lists subfolders for **Choose folder**. `path` may be absolute, `~` or `~/…`; without it the listing starts at home. It also needs an `Origin` header or `Sec-Fetch-Site: same-origin`. The response is `FolderListing`: `path`, optional `parent`, `home`, and `dirs` with `name` and `path`. Files, dot folders and symbolic links are left out. Browsing grants no access.

## Projects

| Route | Request | Response |
| --- | --- | --- |
| `POST /api/project` | `projectId`, optional `profile` (`budget`, `balanced`, `all_in`, or `null` to follow Settings), `mcpServers` (replaces the whole map of `{lead, worker}`), `useHomeFolder`, `checksOutsideSandbox`, `push` (`inherit`, `allowed`, `denied`) | `{ok, project}` |
| `POST /api/project/rule` | `projectId`, `id` (empty for a new rule), `text` (empty to remove it; at most 300 characters). The agents at work get the change, and the Lead a line in the chat | `{ok}` |
| `POST /api/project/folder` | `projectId`, optional `anyway` and `files`. Brings the finished tasks into the project's own folder. `files` are the operator's unsaved ones that are in the way, and `programs` have the folder open: nothing happened then. `anyway: true` goes ahead, and puts the unsaved files that the request names in `files` aside for the update and back after it. `note` says what came of it | `{ok, files?, programs?, note?}` |
| `POST /api/project/folders` | `projectId`, `path` | `{ok, project}` |
| `POST /api/project/folders/remove` | `projectId`, `folderId` | `{ok, project}` |
| `POST /api/project/remove` | `projectId` | `{ok}` |
| `POST /api/launch` | `projectId` | `{ok, url?, running}` |
| `POST /api/launch/stop` | `projectId` | `{ok, running}` |

- Omitted project fields are unchanged. Turning on a setting that an open access card asks for settles that card as allowed. `pushAllowed` is the effective, read-only result of `push` and the global `allowPush`. `folderBehind` counts the finished tasks that are not in the project's own folder yet.
- Adding a folder needs the top folder of a Git repository (`400` "Choose the top folder of a Git repository."). A folder another project owns returns `409` "This folder already belongs to the project X. One repository, one project.". Folders change only while no milestone runs or is held (`409`).
- Remove queues the removal and answers at once. The project goes when its work has stopped and its folders are back (`resync`), and a Shop message says what was done. When it can't (another project is inside the folder, or Git couldn't put a folder back, with Git's message, such as a merge in progress or an ignored file in the way), the project stays, its chat says why, and Remove can run again. Remove returns `409` "Stop the launched project before removing it." while a launch runs. `createdFolder` says whether Remove deletes the folder; otherwise the folder's state is saved on `backupBranch` and reset to how it was when added, with the files that weren't committed put back.
- Launch uses the project's `launch`, recorded by the lead. Kind `open` opens a checked file. Kind `run` runs the lead's command in the project folder with `HOST` and `PORT` from its URL, and returns the URL once it answers (up to 2 minutes). A command without a URL has a window of its own: it starts, isn't tracked, and its `launch` has kind `open` with the `command`. The browser never sends a command or path. A project queued for removal returns `409`.
- There is no merge route. The lead decides merges and the chat reports them as plain messages.

## Settings

`POST /api/settings` takes a partial `SettingsPatch` and returns `{ok, settings}`. Omitted fields keep their values.

| Field | Values (default) |
| --- | --- |
| `chatter` | `chatty`, `brief` (`chatty`) |
| `notifications` | `mentions_deliveries`, `off` |
| `workerLimit` | 1–64 (4) |
| `reservePct` | per provider `codex`, `claude`: 0–100 (5) |
| `switchWorkersOnLimit` | boolean (true) |
| `startOnLogin`, `keepAwake`, `checkUpdates` | boolean (true) |
| `allowPush` | boolean (false) |
| `port` | 1024–65535 (47800), used from the next start |
| `projectsDir` | folder (`~/Slop Machine Projects`) |
| `freeFloorGB` | `null` (automatic), 10, 20 or 50 |
| `profile` | `budget`, `balanced`, `all_in` (`balanced`) |
| `profiles` | per profile: `models`, `maxEffort`, `leadEffort`, `leadModel`, `cheapModel` |

- Model IDs are `provider:model`. In `profiles`, an empty `leadModel` or `cheapModel` is automatic. A patch that removes the selected lead model from `models` returns `400` "Switch the Lead model before removing it from the profile.".
- If `startOnLogin` is saved but the system refuses the login entry, the response is `503` "Preference saved. The system change could not be applied.".
- `POST /api/quit` answers `{ok}` and ends the app. The agents' work goes on at the next start.
- Read-only fields: `providers` (CLI, version, sign-in state, models), `storage` (`appDataGB`, `freeGB`, `freeFloorGB`, `atFreeFloor`), `startPort`, `activePort`, `appVersion`, `appCommit`.

## Updates

`GET /api/update` returns the last `UpdateStatus` without contacting GitHub. `POST /api/update/check` checks now. `state` is `off`, `unchecked`, `checking`, `current`, `available`, `development` or `failed`, with `current`, and when known `latest`, `url` (the release page), `notes`, `publishedAt`, `checkedAt` and `problem`. The app checks one minute after start and then every 12 hours while `checkUpdates` is on. It never installs.

## Attachments

- `POST /api/attachments`: multipart with `channelId` and `file`, at most 50 MB (`413` above). Returns `{ok, attachment}`.
- `GET /api/attachments?projectId=…&images=1&offset=…&limit=…` (default 50) returns `{attachments: ProjectFile[], total}` for a page of the project's Files tab, newest first: its pictures with `images=1`, otherwise its other files.
- `POST /api/messages/<id>/folder` shows the message's `folder` in the system's file manager. The app sets `folder` when it has put packed files into the project's `Finished` folder. `409` when it isn't there any more.
- `GET /api/messages/<id>/collection` sends the files of a message's `collection` as one zip archive. A collection is a selection of files from other messages that the lead sends to pass on; nothing is stored twice.
- `GET /api/attachments/<id>` serves the file inline, or as a download with `download=1` or for types that aren't safe to show. Parts of it can be asked for with `Range`, which browsers do for a `video` and `audio`.

## Skills

| Route | Request | Response |
| --- | --- | --- |
| `GET /api/skills` | | `{skills: SkillRow[]}` |
| `POST /api/skills/state` | `name`, `archived` | `{ok}` |
| `GET /api/skills/files?name=…` | | `{files: SkillFile[]}`, `SKILL.md` first, text up to 256 KB |
| `POST /api/skills/upload` | multipart: one skill's files, each field named by the file's path. A zip, a folder's files or one `SKILL.md`, at most 50 MB | `{ok}`, or `400` with the reason in plain words |
| `GET /api/skills/local-imports` | | `{localImports: LocalSkill[]}` from `~/.agents/skills`, `~/.codex/skills`, `~/.claude/skills` and plugin folders |
| `POST /api/skills/import` | `names` | `{ok}` |

A skill's name is its only identity: an upload or an import with an existing name replaces that skill. A skill row has `name`, `description`, `sourceLabel` (who wrote its current files), `archived`, `uses` (how often an agent was given it) and `command` (listed in the composer's `/` menu).

## MCP servers

| Route | Request | Response |
| --- | --- | --- |
| `GET /api/mcp/servers` | | `{servers: McpServer[]}` |
| `POST /api/mcp/servers` | `{mcpServers}` to add, or `{id, mcpServers}` with one entry to replace that server | `{servers}` |
| `POST /api/mcp/servers/remove` | `id` | `{ok}` |
| `POST /api/mcp/servers/signin` | `id` | `{url}` for a browser sign-in, or `{flowId, userCode, verificationUri, expiresAt, installUrl}` for GitHub's device sign-in |
| `GET /api/mcp/servers/signin/status?flowId=…` | | `{status}` |
| `POST /api/mcp/servers/signin/cancel` | `flowId` | `{status}` |
| `GET /api/mcp/oauth/callback` | OAuth redirect | redirects to `/#settings` |
| `/api/mcp/proxy` | MCP over HTTP, `Authorization: Bearer <session token>` | for agents only |

- A server entry is `command` with `args` and `env`, or `url` (`http` or `https`, no user info, query or fragment) with `headers`. Names are 1–64 of `A–Z a–z 0–9 _ -`, unique ignoring case. Up to 64 servers, arguments and secrets. `command` and `args` expand only `$HOME`, `$PATH`, `$TMPDIR`, `$LANG` and `$LC_ALL` (or `${NAME}`) from the app's environment when the server starts; any other or unset variable stops it from starting. `env` and `headers` values are never expanded.
- On replace, an omitted secret keeps its value, a string replaces it, `null` removes it. Changing the command, arguments or URL needs every secret again and switches the server off in every project.
- `McpServer` lists `envKeys` and `headerKeys`, never secret values, plus `transport` (`stdio`, `http`), `auth` (`none`, `static`, `oauth`), `signedIn`, `locked` and `installUrl`.
- When the credential store can't be read, these routes return `503` "MCP credentials are locked. Unlock your system credential store and reopen Slop Machine.". Sign-in errors are `422`.
- Sign-in `status` is `pending`, `signed_in`, `denied`, `expired`, `failed` or `canceled`. An unknown flow returns `404` "Sign-in request is no longer available.". `expiresAt` is UTC RFC 3339.

## Types

The full types are in `web/src/contract.ts`. The parts other code relies on:

- `Project.status`: `running`, `paused`, `waiting`, `blocked`, `done`. `Project.launch`: `{kind: open|run, label ("Open project" or "Run project"), command, running, url, mergedCheckSkipped}`; `command` is the exact start command of kind `run`, for the operator to read before running it. `Project.folders` lists every repository of the project; the first is the main folder. `Project.rules` are the rules for all work on it (`{id, text}`), the oldest first. `warmFolders` are set by the lead only.
- `Channel.kind`: `shop`, `project`, `thread`.
- `Author.kind`: `operator`, `intake`, `lead`, `worker`, `tester`, `reviewer`, `app`.
- `Message.kind`: `text`, `app`, `plan`, `replan`, `question`, `delivery`, `check`. `detail` holds raw technical text behind a plain message. `action` marks a control or an answer to a card. The chat shows no message for a control or an answer with an `optionId`, which was pressed: the card or an app line says it. An answer without one was typed, and is shown.
- Cards:
  - `plan`: `rev`, `parts` (`id`, `title`, `status`, `detail`).
  - `replan`: `rev`, `kept`, `cancelled`, `added`. It comes only when a part was cancelled or added.
  - `question` (the app's, or an agent's own message; an emoji of the operator's or a reply answers an agent's): `question`, `setup` (what the operator does to set up what the Lead asks for: `text`, `server`, and `done` once the project can use that MCP server), `assumption`, `continuing`, `blocking`, `options`, `answered`, `answerMessageId`, `folderPicker`, `waitingParts` (the parts that wait for the answer; none on a blocking question means all), on a start card `start` (`existing`, `adding`, `first`, `assuming`, `installs` and `programs`: what Start lets the app install, in words and by name; `question` is what the lead understood), `permission` (`kind`: `mcp`, `useHomeFolder`, `workerCommandsOutsideSandbox`, `push`, `skillImport`, `program`; `projectId`, plus `programs` with the names the app would install, and `serverId`, `role`, `serverRevision` for MCP), `permissionGranted`, and on an operator-changes card `changes`: the files it asks about as `{path, state}`, where `state` is `modified`, `added`, `deleted`, `untracked`, `unmerged` or `pointer`.
  - `delivery`: `milestone`, `title`, `commit`, `folder`, `folders` (`id`, `name`, `path`, `commit`), `tryIt`, `check`.
  - `check`: `part`, `cmd`, `exit`, `ok`, `outputTail`, `treeId`.
- `Part.status`: `queued`, `running`, `merged`, `cancelled`, `blocked`. In a multi-folder project `Part.folder` names the folder the part changes. `Part.provider`, `model` and `effort` are the planned ones until its worker starts, then the ones it runs on.
- `Milestone`: `name` is a few words for lists, `title` says what it delivers.
- `Member`: `provider`, `model` and `effort` are those of its latest session. `Member.state`: `idle`, `running`, `waiting` (a worker between turns or not started), `offline` (finished). `worked` on a worker's `Member` and on a `Milestone` is how many seconds it took in the runs that ended, and `since` when the one that goes on began. `Milestone.state`: `done`, `current`, `next`.
- `InboxItem.kind`: `question`, `delivery`, `mention`.
- `ProviderUsage`: `windows` (`name`, `usedPct`, `resetsAt`), `reservePct`, `atReserve`, `fresh`, `observedAt`.
- `SearchHit.kind`: a message kind, `file` or `commit`.
- `Effort`: `low`, `medium`, `high`, `xhigh`.

`contract.ts` also declares fields the server sends that the UI doesn't read: question `commitMessage` and `waitingParts`, and `skillName` in a skill-import `permission`; delivery `changedFiles`, `mergedCheckSkipped`; provider model `efforts`.

## Turn schemas

`contract/schemas` holds the JSON schemas Slop Machine sends to providers for structured replies. `embed.go` lists them. See `contract/schemas/README.md` for how to change one.

- **Intake**: `route` (`new`, `existing`, `ask`, `answer`, `image`), `project_id`, `forward_text`, `name`, `folders`, `question` (`text`, `options`), `reply_md`, `image`.
- **LeadTurn**: `replies` (`text`, `to` with the names of the workers it is for or empty for the operator, `detail`, which the chat shows folded, and `on`, the number of the message it answers or puts an emoji on), `answered` (IDs of the open cards the chat answered), `questions`, `rules_added` (new rules for all work on the project), `assumptions_changed` (new notes of the Lead's), `assumptions_dropped` (IDs of rules and notes that no longer hold), `plan`, `roadmap` (`requirements`, `milestones`), `review` (`milestone`, `revision`, `verdict`, `summary_md`, `launch`), `done`, `go_on` (stopped or paused work starts again), `waiting` (`part`, a stopped part, and `on`, the ID of the part or the open question it waits for), `start` (`understood_md`, `existing_md`, `adding_md`, `first_md`, `assuming_md`, `folder`, `brief_md`, `requirements`, `milestones`). A question has `text`, `steps` (what the operator does to set up what the Lead needs), `options` (`label`, `detail`), `assumption`, `blocking` and `parts`. A plan has `milestone`, `revision`, `based_on_revision`, `parts`, `changes` (`keep`, whose parts the app adds to `parts`, and `cancel`) and `workspace` (warm folders). A part has `id`, `title`, `goal`, `requirements`, `depends_on`, `check`, `model`, `effort`, `narrow`, `image`, `skills`, `needs` (`server`, `role`), `access_needs` (`access`, `what`, and `program` for one the app installs), `folder`, `submodules`, `read_submodules`, `seed_folders`.
- **WorkerReport**: `status` (`done`, `blocked`), `summary` (for the lead), `message` (for the chat), `blocker`, `attachments` (the pictures, when the app asked for one).
- **OperatorChanges**: the lead's judgment of the operator's uncommitted files: `commit`, `commit_message`, `ask`, `question`.
- **Tester**: `summary` (for the customer: what it tried, and what it could not try and why) and `needs` (a program the sandbox refused, or null).
- **Reviewer**: `tried` (for the Lead), `message` (for the worker, in the chat; null when there is nothing to fix), `detail` and `files` (paths in the part's folder, attached to the message).
- **Answer**: `answer`, the reply for `/status`, `/how`, `/why`, `/teach`, `/learn` and `/approved`; after the last two it can be empty.
