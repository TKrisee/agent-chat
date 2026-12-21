# Engine and UI contract

Agent Chat serves the UI and API on IPv4 loopback. The TypeScript wire types and client operations are in `web/src/contract.ts` and `web/src/http-engine.ts`. The handlers are in `internal/server`. IDs are opaque strings. The local operator ID is `operator`.

## Session and transport

The launch URL carries a single-use token in the `t` fragment. The client sends the token in the `Authorization` header to `POST /api/session` and removes the fragment. The response sets an HttpOnly, SameSite Strict cookie scoped to `/api`. Later API calls use the cookie. The server validates the host and checks the origin on writes.

`GET /api/snapshot` returns the current `Snapshot`, including its event sequence. The Shop channel ID is `shop`. `GET /api/events?since=<seq>` streams server-sent events. A reconnect uses `Last-Event-ID` when present. Apply events in sequence and ignore duplicates. A `resync` event requires a new snapshot.

`GET /api/messages?channel=<id>&before=<seq>&limit=<count>` returns `{messages}` in chronological order. The `before` cursor is exclusive. The limit is at most 200 and defaults to 200. Message sequence numbers come from message creation events.

## Chat and interactions

The JSON operations below use the authenticated session. Successful mutations return an `ok` flag where the handler supplies one. Errors return a non-success status and an error message.

| Method and path | Request or purpose |
| --- | --- |
| `POST /api/send` | Send a message with `channelId`, `clientId`, `text`, and optional reply, attachment, skill, ping, or member routing fields. |
| `POST /api/read` | Advance the read cursor with `channelId` and `seq`. |
| `POST /api/answer` | Answer a question with `messageId`, `clientId`, and text or an option ID. |
| `POST /api/control` | Send a project control with `projectId`, `clientId`, and `action`. |
| `POST /api/edit`, `/api/delete`, `/api/react`, `/api/pin` | Edit or remove a message, change a reaction, or change its pinned state. |
| `POST /api/unread` | Mark the channel unread starting at the message identified by `messageId`. |
| `POST /api/inbox` | Resolve an inbox item. |
| `GET /api/search` | Search messages, cards, and attachment names. |

A send retry is deduplicated by principal, channel, and client ID. The saved message does not prove that an agent consumed it. Provider sessions are ephemeral. The app recovers from its own persisted state.

## Projects and settings

`POST /api/settings` applies a partial `SettingsPatch` and returns `{ok,settings}`. The editable fields and their types are defined in `web/src/contract.ts`. Omitted fields keep their saved values. Provider status, storage observations, and the active port are read-only.

The cost profiles are `budget`, `balanced`, and `all_in`. Each profile contains allowed model IDs and effort limits. Model IDs include the provider. A profile can select a lead model and a cheap model. In a profile patch, `null` for either model restores automatic selection. An omitted model keeps its preference. The server rejects a patch that removes an explicitly selected lead model from the allowed list.

`POST /api/project` accepts `projectId` and optional `profile`, `mcpServers`, `useHomeFolder`, and `checksOutsideSandbox` fields. An omitted field is unchanged. A null profile clears the project override. The response is `{ok,project}`. Home access and checks outside the sandbox are separate project settings.

`POST /api/project/folders` adds a project folder. `POST /api/project/folders/remove` removes one. `GET /api/folders` lists directories for the folder picker. `POST /api/launch` and `POST /api/launch/stop` operate on a project's verified launch intent. The browser does not submit a launch command or path.

## Skills and MCP

`GET /api/skills` returns the skills library and source information. The API also provides `GET /api/skills/local-imports`, `GET /api/skills/files`, and `GET /api/skills/export`. Use `POST` for `/api/skills/refresh`, `/api/skills/state`, `/api/skills/sources`, `/api/skills/sources/resolve`, `/api/skills/import`, and `/api/skills/upload`. Use the current client and handler types for each operation. A source can be pending or failed. A saved source is not proof that its skills were imported.

`GET /api/mcp/servers` lists MCP descriptors. `POST /api/mcp/servers` accepts an optional `id` and an `mcpServers` map. `POST /api/mcp/servers/remove` removes a server. A signed-in GitHub device-flow descriptor includes the optional `installUrl` for the Agent Chat GitHub App. See the [MCP registry handler](../internal/server/mcp.go).

`POST /api/mcp/servers/signin` accepts `{id}`. Browser authorization returns `{url}`. `GET /api/mcp/oauth/callback` returns to Settings after browser authorization succeeds. See the [OAuth handlers](../internal/server/mcp_oauth.go).

GitHub device sign-in returns `{flowId, status, userCode, verificationUri, expiresAt, installUrl}`. The initial `status` is `pending`. `expiresAt` is a UTC RFC 3339 timestamp. `installUrl` points to the [Agent Chat GitHub App installation page](https://github.com/apps/agent-chat-orchestrator-mcp/installations/new). The API returns the code the operator enters on GitHub. The app keeps the separate device code and OAuth tokens private.

`GET /api/mcp/servers/signin/status?flowId=…` returns `{status, message?}`. The possible statuses are `pending`, `signed_in`, `denied`, `expired`, `failed`, and `canceled`. `POST /api/mcp/servers/signin/cancel` accepts `{flowId}` and returns the same status shape. Cancellation stops pending polling. Unknown flows return `404`. The start, status, and cancel endpoints require an authenticated browser session and return `Cache-Control: no-store`. See the [device sign-in handlers](../internal/server/mcp_device.go).

## Files and updates

`POST /api/attachments` accepts a multipart upload. `GET /api/attachments` lists project attachments. `GET /api/attachments/<id>` serves an attachment, with `download=1` for download.

`GET /api/update` returns cached update status. `POST /api/update/check` fetches release metadata and returns the status. The operator opens the release page to download an update.
