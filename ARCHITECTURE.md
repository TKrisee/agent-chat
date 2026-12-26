# Slop Machine architecture

Read this before you change the code. It describes how Slop Machine works today and the rules every change follows. `README.md` lists every user-facing feature. `contract/api.md` is the HTTP and event API. Those two files and this one are the whole documentation.

## The big picture

Slop Machine is one Go program, `cmd/slop-machine`, that runs on the operator's computer on macOS, Linux and Windows.

- **The server** (`internal/server`) listens only on IPv4 loopback and serves the API and the web UI.
- **The web UI** is Preact and TypeScript in `web/src`. Vite builds it into `web/dist`, which the binary embeds when it is built with the `frontend` tag.
- **The store** (`internal/store`) is one SQLite database in the app's data folder.
- **The project engine** (`internal/project`) runs every project's work.
- **The agents** are the operator's own CLIs, Codex and Claude Code. The app starts them and drives them (`internal/runner`). It never calls a model API itself.
- **Git** does all the version control. The app runs the operator's own `git`, with their config, hooks, SSH agent and credential helpers (`internal/workspace`).
- **`gh`** opens and merges GitHub pull requests (`internal/githubpr`).
- **mise** installs the programs a project needs and the computer doesn't have (`internal/tools`).

`cmd/slop-machine/main.go` wires everything together. In order, it:

1. takes the data-folder lock (`.instance.lock`), so a second start only asks the copy already running to open the browser, through a local socket (`launcher.go`);
2. opens the store;
3. listens on the saved port, or on any free port;
4. opens the skill library;
5. probes the CLIs (`providers.go`);
6. starts the engine (`agents.go`);
7. prints or opens a one-time sign-in link.

`make build` builds the real app. `make build-service` builds without the UI, and agents stay off in that build unless you pass `--enable-agent-runs` (`startup_development.go`, `startup_frontend.go`).

### Debugging

`make debug` builds the app with the `debug` build tag, and then `internal/debug` writes to `debug/` in the data folder, for people and agents who look for a fault. In every other build that package is empty, the page's part is left out (`web/src/debug.ts`), and nothing is written.

- `<start>-app.log` is what the app did, one line each: requests, turns with their model and folder, what a running turn was told, commands and checks, `git`, `gh` and mise, each with how long it took. Lines with `msg=page` come from the browser: errors, how long loading took, when the page came back into view, when it stood still, and where the focus was when an emoji or a paste came in.
- `<start>-<role>-<n>.jsonl` is the whole talk with one agent process: `about` it, `to` it (prompts, messages) and `from` it (tool calls, results, answers). All Codex sessions share one process and so one file, `<start>-codex-<n>.jsonl`. A line over 256 KB, mostly a picture, is cut. The operator's Codex settings and the token for the app's tools are left out.

To read what a Claude worker did, for example:

```sh
jq -r 'select(.from.type?=="assistant") | .at + " " + (.from.message.content[] | .text // .thinking // (.name + " " + (.input|tostring)))' debug/*-worker-*.jsonl
```

What is older than three days goes when the app starts or an agent does. The files hold the project's content and the account's email address, so keep them to yourself. New code logs with `slog.Debug`, or `defer debug.Took(…)(&err)` for a step.

### The data folder

The data folder is `<user config dir>/SlopMachine`, or the folder `--data-dir` names. It holds:

- `agentchat.sqlite3`: the store. The app was called Agent Chat before, and names that existing data or running agents depend on stay: this file, `refs/agentchat/`, `.agentchat-work`, `.agentchat.json`, the `Agent-Chat-Change` trailer, the credential store's service, the login item, the session cookie and the name of the tool server;
- `context/`: files the app writes for agent turns, such as each project's `context.json` packet and operator-changes inputs;
- `worktrees/`: the worker copies, the copies for reviews and conflicts, and each project's package cache (`cache-<project>`). On macOS their names end in `.noindex`, so Spotlight leaves these many files alone;
- `checks/`: the scratch folder of each check run;
- `skills/`: the skill library, one folder per skill;
- `tools/`: mise and the programs it installed;
- `debug/`: the logs, only in a debug build.

Each run and each agent turn gets its own temporary folder, `/tmp/ac-<hash of data folder>-…` (`internal/checkscratch`).

## The life of a request

### 1. Chat message to the engine

`POST /api/send` saves the operator's message (`store.Send`) and then calls `Engine.Submit`, which only wakes the engine. The database is the outbox. A message is pending until a row in `handled_inputs` marks it handled. `Store.PendingProjectInputs` lists the pending ones, and `SaveProjectState(…, inputs, …)` marks the messages a turn heard handled in the same write that saves the state.

`Engine.Run` (`internal/project/engine.go`) is the single loop. Each time it wakes, it:

- loads every project's state;
- starts control messages, which carry an action (`handleControl`: stop, pause, resume, remove). The customer pressed a button and wrote nothing, so no agent can answer it (`Post` in `internal/store`). Agents read Stop, Pause and Resume with the chat, as a line without a number that says what the press means (`pressed` in `chat.go`): one who starts afterwards would otherwise take an old pause for a current one. Stop and Remove cancel the project's running job. Pause lets its running turns finish, and `ask` starts no new one. A running build takes Pause and Resume at once (`toBuild`), so the chat goes on meanwhile;
- starts the one answer to `/status`, `/how`, `/why`, `/teach`, `/learn` or `/approved` (`answerOnce`), which runs beside the project's work. A tagged worker that is running answers `/status` itself;
- starts Shop messages (`intake`);
- hands every waiting chat message to its agent (`handOver`), and starts a Lead turn when some wait for the Lead (`talk`);
- starts the Tester of a project that was just imported (`tryOut`);
- applies what such a turn changed (`applyHanded`), when no build runs that does it itself;
- starts `execute` for every project that is neither parked nor done. A milestone whose parts can run (`building`) goes on beside the Lead's answers, also after a restart. Other work, and work whose next step needs the Lead (`deferred`), starts once the Lead has answered what waits for it.

The loop runs at most one writer of a project's state. Other projects run at the same time.

#### The project chat

One system carries every message (`chat.go`, `inbox.go` and `talk.go` in `internal/project`, `chat.go` in `internal/store`). An operator's message, an agent's `post_message`, a Lead reply and the `message` of a worker's report are all rows in the project's channel. A message to several agents is a row for each, which the chat shows as one (`together` in `cards.ts`). A row that names a member stays pending until that member has it, and so does an untagged one of the operator's, for the Lead. A running Lead turn gets a message at its next tool call, and it makes none while it thinks or writes a plan, which can take minutes. When it hasn't taken a message of the operator's after 20 seconds, the message is taken back (`steerTurn`), a short turn beside it answers (`answerOnce`), and the busy turn is offered the message again with that answer (`leadLine`). Codex takes a message at once, so the app can't tell there whether the turn has read it. An agent's row that names no one is for the operator: no agent is handed it, and any agent can look it up with `read_chat`. Agents read each message with its number (`seq`), its time and its reactions (`chatLine`). An emoji they send `on` such a number, with `post_message` or in a Lead reply, becomes a reaction instead of a row (`Post` in `store/chat.go`). Words `on` a number are an answer to that message (`reply_to`): the chat quotes it above them, and highlights an answer to the operator. With `ask`, a `post_message` to the operator is a question card with the agent as its author, so it stays in the Inbox until it is answered. A button, an emoji or a reply answers it (`answerTo` in `store/messages.go`), and the answer goes to the agent who asked, or to the Lead when that one has finished. Several agents may answer one message of the operator, but not with the same: the first time an agent answers one that another has answered, `post_message` posts nothing and returns that answer (`OthersAnswer`), so that the agent writes only what is new. An agent's reaction waits for nobody and wakes nobody. The operator's goes to the running turns of the message's author and of the Lead (`Reacted` in `inbox.go`), with what the operator last wrote on that message, which the author may not have got; it starts no turn, and the others read it with the chat. The app itself writes to the Lead in three cases: a project can use another MCP server, after it was switched on or after the sign-in it was waiting for (`announceMCP` in `store/mcp.go`); a part stopped (`partStopped`); or workers are free (`offerWork`).

`addressee` decides who gets a message: the worker it names while that worker's part is unfinished, and otherwise the Lead. The Lead also gets what the operator writes to a worker who can't go on: the work is stopped or paused, or its part waits for an answer or for the Lead. A part that rests for another one goes on with the operator's message, like with any other.

| The member | How it gets the message |
| --- | --- |
| is in a running turn | `handOver` steers it into the turn (`runner.Turn.Steer`): Codex takes it at once, Claude at its next tool call, except the one that hands in its answer. A `run_host_command`, `run_check` or `make_picture` that runs then returns early, so it answers at once, and the command goes on: a later call gets its result (`mcpproxy.Background`). A turn that ends first leaves it pending. News of a connection waits for the Lead's next turn, whose session has it. |
| is a worker without a turn | It starts its turn with it (`workerChat`). |
| is the Lead without a turn | `talk` runs a Lead turn beside the work. Messages that came until its session is open are read together. |

- **The Lead's seat.** One Lead turn runs at a time in a project, whether it is a review, a repair or a talk (`takeLead`, `leave`). Messages it heard count as handled when its result is saved (`save(…, inputs…)`), so a turn that fails or a restart leaves them pending.
- **Talks never wait for the work.** A talk reads a copy of the project's state and posts its replies at once. When it changes the project (a plan, a question, an assumption), it hands a `stateChange` to the project's one job (`hand`): a running build applies it between two of its steps, and any other step stops for it as for Stop, and goes on afterwards. When the plan has moved on since the talk read it, the messages wait again. When Start was pressed while the Lead read a message, the work waits for that talk and goes by the newer start card it wrote (`applyStart`).
- **Going on after a stop.** The Lead returns `go_on` when the operator says in the chat that stopped or paused work should go on. That does what Resume does (`goOn`). A message from before the Stop can't, also when the Lead was still reading it (`ControlSeq`).
- **The Lead's questions** are answered in the chat. The Lead reads the answer like any message and names the questions a message settles in `answered`. When the operator picks one of the meanings a question offers, that press is a message too, but it carries an action (`ChoiceAction`), so the chat shows it on the card only. A question can carry `setup`: what the operator does to set up a tool the Lead needs, each step with the MCP server it is for. When a project can use a server, or can't any more, `announceMCP` tells the Lead and ticks that server's steps off or opens them again (`tickSetup`). That news settles such a question like an answer. Buttons on the app's own cards go to `answerCard`.
- **What agents see.** Every Lead turn starts with the members, its open questions and the latest messages (`leadChat`), a worker's with what was written to and by it. `prompts/chat.md` holds the rules for writing. The app changes nothing in a message except passwords and keys (`hideSecrets`).
- **Files.** `post_message` and `note_finding` take `files`, and the Reviewer's answer has them too. The app reads them at once from the folders the agent works in or its TMPDIR (`workplace.read`), because both are gone later, and saves them as the message's attachments. An agent reads of a message's files, also the operator's, as `[attached: path]`: the app writes them down in the project's context folder, which every member can read (`keepFiles`). A project's first request names its files the same way.
- **No long silence.** The customer can't tell long work from a hang. Once a minute `checkIn` (`checkin.go`) looks at the running turns with a seat: where all of a project's have written nothing for 10 minutes, it steers the one that has been silent the longest to say how far it is, with the time and when its turn began, because an agent has no clock. For the same reason a command's result says how long it took. An agent that takes the question works, whatever it answers. One that doesn't take it for another 10 minutes, though a command of the app's doesn't hold it up, may be stuck, and the app says so in the chat. It never stops a turn itself. Codex takes every message at once, so there only the time in the line shows a hang.
- **Free workers.** The Lead plans the order of the work before it knows how long the parts take and what waits for the customer. Once a minute `offerWork` (`checkin.go`) compares the parts being worked on with what waits: the rest of the milestone and the milestones after it. When at least two more wait than run for 5 minutes, and the worker limit leaves room, it writes to the Lead, once for the same state. What the Lead starts makes a new state, so it looks again until it finds nothing more. The Lead then splits parts, brings later work forward or moves what waits (`prompts/lead.md`).
- **Members are general.** Anything with a row in `project_members` can write and be written to, except the Tester, which takes no messages, and the Reviewer, which only its worker can write to. A new role needs that row, `chatTools` in its turn and a `seat` while it runs.

### 2. The Shop: where a message goes

`Engine.intake` (`intake.go`) opens one Codex or Claude turn with the `Intake` schema (`contract/schemas/Intake.json`, prompt `prompts/intake.md`). It only finds out where the message goes:

- `answer`: reply in the Shop;
- `image`: make a picture, with the pictures attached to the message as references (`operatorImage`);
- `existing`: forward the message to that project's Lead (`forwardIntake`);
- `new`: open a project (`openProject`);
- `ask`: ask which project or folder is meant. The question's card is its only record: an answer runs `intake` again with the request, the question and the answer (`shopRequest`).

`namedFolders` accepts only folders written in the operator's own words, so no agent guesses one. Without any, `freeFolder` picks a free name in the projects folder.

`openProject` then sets the project up:

- **A new folder:** `workspace.Create` runs `git init` and makes an empty first commit.
- **An existing repository:** `Attach` creates the project's private integration branch `refs/heads/slop-machine/<id>` at the checked-out tip. A project the app created uses `refs/heads/slop-machine/work`.
- `store.CreateProject` saves the project, its channel and its first `projectState` in one write, which also marks the Shop message handled.

### The start card

A new `projectState` has `Starting` set, and nothing is built until the operator presses Start. While it is set and no question is open, `executeMilestone` runs `prepareStart` (`start.go`): a turn in the Lead's own session that returns the start card with the brief, the requirements, the roadmap and the first plan (`LeadTurn.start`), or one question when the request is unclear. For an imported project the turn can read its folders. What the Lead learned there goes in the brief, which every later turn gets; no document is written into the repository.

The card is an ordinary blocking question in the store with `start` set, so it parks the project like any other. Messages in the chat go to the Lead as always. Its talk can return a new card, which closes the old one (`applyStart`). When the customer says yes in the chat, the Lead names the card in `answered`; only an operator's message can do that (`saidStart`). `answerStart` takes the card's own answers: Start clears `Starting`, and a folder moves a project that is still empty (`moveProject`).

**The Tester** (`tester.go`) tries an imported project out while the Lead reads it. The loop starts it beside the project's own work and without a worker slot, so nothing waits for it. It is one turn with the `Tester` schema and `prompts/tester.md`, in the sandbox and with the MCP servers of a worker, with the time a look of the Reviewer has. It works in folders of its own from `PrepareFolders`, with every submodule, and `Drop` removes them when it ends. `flushCleanup` waits for that, because the project's state doesn't name them.

It notes each finding with the app's `note_finding` tool, so a run that ends early has still told what it found. At the end it writes one message in the chat. With findings it is for the Lead, which gets it in its running turn or in a talk, and puts what matters on the card. When the sandbox refused a program the project needs, the report names it in `needs`, which goes to the Lead with the message. Once the project allows commands outside the sandbox, `newTest` starts one more run, which has `run_host_command` (`letOutside`). The run is only in memory: a restart, or Stop and Resume, starts a new one as long as no card is written. Stop and Remove take effect once the Tester has ended. The app downloads no browser. The Tester uses one when a browser's MCP server is on for the workers.

### 3. The Lead's plan: milestones and parts

A plan (`plan` and `partSpec`, in `contracts.go`) is one milestone with its parts. Each part has:

- a goal and requirements;
- `depends_on`;
- one check command and its timeout;
- a model and effort;
- skills and needs;
- its folder and submodules;
- seed folders (ignored folders to copy into the copy, such as build caches).

The Lead writes every plan: with the start card, in review, in follow-ups and in repairs. When the customer changes what the project should become, the same turn returns a `roadmap` (`changedRoadmap` in `contracts.go`): new or changed requirements, and every milestone that isn't delivered yet. New work for a finished project is a roadmap that goes on after its last milestone.

The Lead is one long-lived channel per project, kept in memory (`Engine.lead` in `milestone.go`). `releaseLead` closes it, and a restart opens a fresh one. Every Lead answer uses the `LeadTurn` schema and goes through one step, `applyLead` (`revision.go`). That step applies replies, questions, a plan revision (`stageRevision`, then `applyRevision`), a review or `done`.

The project's rules (`internal/project/rules.go`, table `project_rules`) are what the customer decided for all work. They are apart from the project's state, because both the Lead (`rules_added`, `assumptions_dropped`) and the customer (**Rules** tab, `POST /api/project/rule`) change them at any time. Workers and the Reviewer get them with every turn, the Lead with every turn, and the agents at work hear of a change at once (`RulesChanged`). The Lead gets the customer's change as a line of the app's in the chat, and changes the plan when it has to. The Lead keeps them to 40, so that everyone can read them all.

### 4. Running a milestone

`execute` (`milestone.go`) runs after any wait has ended. It calls `executeMilestone`, which:

1. resumes a delivery that was in progress (`bringBack`, then `deliver`);
2. has the Lead judge the operator's uncommitted files (`judgeOperatorChanges`, see below);
3. decides whether the finished parts go online (`prepareMilestoneMode` in `publish.go`);
4. writes the context packet (`contextPacket` in `turns.go`), with the Lead's notes in `Assumptions`, each under an ID (`noteID`) by which the Lead drops it when it no longer holds. It is long: a worker gets its goal, the text of its requirements and the project's rules in its first message, and searches the packet for the rest;
5. runs the parts (`runParts` in `wave.go`).

`runParts` starts every part whose dependencies have finished, combines each one as it finishes, and starts the next, up to the global **Worker limit**, which is shared through `Engine.slots`. A planned check or a `run_host_command` that may take longer than two minutes also needs a place in `Engine.heavy`, one for every two cores (`room` in `check.go`): such commands use several cores each, and too many at once run each other out of time. The time limit counts from the start, and after 10 minutes of waiting the command starts anyway. The Lead knows that limit when it splits work (`workers_at_once`). It says how long a milestone takes from what earlier ones took in all projects (`Store.WorkTimes`, in `times.json` beside the context packet). A `store.Clock` on each worker and milestone adds up the time that really ran, so a stopped project or a closed app doesn't count. A revised plan applies between two of these steps: workers of parts it doesn't keep stop, the others run on, and new parts start at once. For each part, `runPart`:

- makes or resumes the part's copy (`prepareWavePart`, in `part_workspace.go`);
- opens a worker channel with the `WorkerReport` schema and `prompts/worker.md`. When an earlier worker of the part was stopped in that copy, such as by closing the app, a Claude worker goes on with its session (`KeepSession` in `runner/claude_session.go`): Claude Code keeps it under an ID made from the copy's path, and it is deleted with the copy. Any other Claude session keeps nothing: `Close` asks Claude Code to quit, so that it deletes the session's long outputs, before it stops it. Codex and every other role start a new session;
- tells the worker to call the app's `run_check` tool after its last edit.

The tools the worker gets come from the MCP proxy:

- `run_check`;
- `get_finished_work`: its copy starts at what was combined by then, and this brings in what was combined since (`workspace.Update`). The work goes on top as one commit, and `Worktree.Base` moves with it. A conflict leaves the copy as it is, for the combine step to resolve;
- `run_host_command`, where the project allows commands outside the sandbox;
- `post_message` and `read_chat` (`chat.go`);
- `read_history` (`history.go`), which the Lead has too: the latest commits, what one changed, or what differs between two. The app runs that Git command in the operator's repository, whose settings no agent can write (`workspace.History`).

The worker installs the packages it needs itself, inside its copy. A worker turn ends `done` or `blocked`. A part has one turn, and a second one when the Reviewer found something.

### 5. Checks

The worker's own `run_check` result is the only proof. Nothing runs the check again, unless the operator's branch moved (see Review and delivery).

`workerCheckTool.run` (`worker_run_check.go`), which `mcpproxy.Background` runs beside the call until the turn ends, goes through `workspace.Check` (`workspace/work.go`), which:

1. commits the worker's files in its copy;
2. runs the check right there through `checks.Executor.Run` (`internal/checks`), with the copy's build caches;
3. puts the copy back to the commit with `git reset --hard` and `git clean`, in each submodule too. Ignored folders stay.

In the app's own copies Git may save what it compared (`GIT_OPTIONAL_LOCKS=1` in `gitIn`), so it doesn't read and write large files again at every check. In the operator's folders it may not.

The commit is the proof, and it is what gets combined and delivered.

On finish, `runPart` requires a passing result for the commit that holds the finished files (`workerCheckTool.result`).

A part that can't go on holds up only what builds on it (`partStopped` in `repair.go`): the app writes to the Lead, which has to say in that talk how the part goes on (`settled`): with a reply to its worker, a revised plan, what it waits for, or a question to the operator that names the part. The note is the only record. The part waits while it is pending (`stopped`), also over a restart, and then starts again in its folder. A worker that reports `blocked` waits for something and hasn't failed. When the Lead says nothing about it and its own question to the operator is open, the part waits for that answer (`WaitForAnswer`). A part that lacks something of another part, or the answer to someone else's question, rests once the Lead has put it in `waiting`: the part's record keeps what it waits for (`store.Part.WaitsFor`) until its status changes. It starts again when that part is finished, the question is settled or any message for its worker comes, so the Lead can't both write to the worker and let the part wait. `canWait` ends a wait for something that can't come any more, such as a part that itself needs this one. A failed check, a stalled turn, a finished part that can't be combined or a Deny on the part's access card is a failure, and what else fails before the Lead has looked belongs to the same one. The third in a row, with no part finished in between (`Failures`), pauses the project (`pauseOnFailure`). So a large milestone can have many, but one where nothing works stops early.

When the merged check or the delivery fails, the Lead gets a repair turn (`repairWorkFailure`). A part that is saved as finished but isn't on the integration branch yet gets there too, and nothing new starts before. After two such repairs in a milestone (`Repairs`), the next failure pauses the project. So does a used-up turn allowance, which grows with the parts the Lead adds, except for an open failure or its review (`applyRevision`). Resume starts all three counts again.

For a milestone with several parts, the Lead can add an integration part that depends on all the others. Its check runs on the combined code. Otherwise the delivery reports "merged check skipped" (`plan.sinks` in `delivery.go`).

**The Reviewer** (`reviewer.go`) tries a part once its check has passed and before it is combined, while the worker's session is still open. `runPart` calls `reviewPart`, which:

1. opens a session with the `Reviewer` schema and `prompts/reviewer.md` on a model of the cost profile (`openTrying`, which the Tester uses too): another provider's first, then another model of the worker's provider, then the worker's own. `SessionOptions.Exact` keeps the switch at a usage limit from choosing instead. It has the sandbox and the MCP servers of a worker, `read_chat`, and `run_host_command` where the project allows it;
2. gives it the goal, a file with the diff (`workspace.Diff`), the check's result and the worker's chat. After 20 minutes the app asks for its answer with what it has seen by then (`callTime`), and after 30 it ends the look. A look runs inside `workspace.Check`, which puts the worker's folder back afterwards;
3. posts what it finds as "Reviewer → Worker 1" and runs the worker's next turn with it. That turn needs a passing check like the first, and its report's `message` is posted as the answer;
4. lets it look once more, in a new session. What is still open then is posted to the Lead.

What came of it, with what the Reviewer says it really tried, is the part's `partReceipt.Review`, which the Lead's milestone review gets as evidence (`projectState.reviews`), and findings are learning evidence. These messages go to their members in the app's own prompts, so they are posted as handled (`ChatPost.Given`). Each look is a session of its own, so what the Reviewer started ends before the worker goes on. The Reviewer's turns don't count against the milestone's allowance. A Pause starts no look: the finished part counts, and its review says that nobody tried it. When it has no model, fails or runs out of time, the part goes on and the review says so. A `narrow` part and one that changed nothing get no Reviewer.

A Stop ends a look. `finishedBefore` in `parts.go` then takes the part up at its review: the part's thread ends with a check that passed on the commit its folder has, and nobody has written to the worker since (`store.PartReport`). A part the Lead plans anew gets a line in its thread, so its worker starts. The worker's new session gets its part only when the Reviewer finds something.

### 6. Combining parts

`combine` (`parts.go`):

1. puts the part's changes on the folder's integration branch as one commit, with `git merge-tree` and without a copy (`workspace.Combine` in `workspace/combine.go`). A submodule's changes are combined in its own repository;
2. on a conflict, sets up a copy with Git's conflict marks (`PrepareConflict`) and gives a worker a turn to resolve it (`Resolve`).

A part whose check passes without changing a file is finished and has nothing to combine. A milestone in which no part changed or packed anything goes to the Lead as a failure.

**Packed files.** What the customer gets as a file, such as a packed game, has no place in Git. The worker puts it into `Finished` in its copy, and `giveFiles` copies it into `Finished` in the project folder once the part is combined (`workspace.HandOver` in `finished.go`), in a folder of its own that shows up once it is complete. The chat message has the button that opens it (`Message.Folder`). `PointGit` keeps `Finished` out of Git with a line in the repository's `info/exclude`. `partReceipt.Files` tells the Lead's review what the customer got, and lets a milestone that only packs be delivered.

`finishPart` saves the receipt first. It then moves the integration ref with Git's compare-and-swap (`update-ref new old`, `workspace.Advance`). After a crash, or once a part has to be redone, `syncIntegration` lines the ref up with the finished parts (`lineUp`): they keep the order they were combined in, and where a part between them went, `Combine` puts those after it on the work before it.

### 7. Review and delivery

`prepareDelivery` turns the milestone into one candidate commit per changed folder, with the files the workers checked (`workspace.PrepareDelivery`), and sets up one copy of each for the review. Then `deliver` runs these steps:

1. **Review.** `reviewDelivery` asks the Lead to review the candidates (`accept` or `rework`), with the check's result and what the Reviewer said about each part. An accept on a non-final milestone must include the next plan. Every milestone gets a Lead review.
2. **Catching up.** `catchUp` is the one path for a branch the operator moved while the agents worked. `DeliveryState` asks Git, for each folder, whether the candidate is already delivered or no longer goes on the operator's branch. `workspace.CatchUp` puts a moved folder's work on the branch's newest commit. Then every sink part's check runs once more in the part's own copy, moved to those commits (`checkAgain`), with the folders the milestone didn't change as the operator has them now. A conflict or a failed check restarts the milestone on the new base and goes to the Lead like any failed work (`restart`).
3. **Rehearsal.** `CheckDelivery` asks Git in every folder, before anything is written, whether the delivery would overwrite something (`git read-tree -m -u -n`, in `workspace/delivery_refusal.go`), and runs `git lfs fsck` when the project uses LFS. In a folder that refuses, `git merge --ff-only` refuses too and names all the files. An ignored file in the way is found only by the delivery itself.
4. **Delivery.** `Deliver` fast-forwards each folder with `git merge --ff-only --no-overwrite-ignore --no-autostash`. Changed submodules go first.
5. **Finish.** `finishDelivery` adopts the delivered commit as the next base (`AdoptDelivery`; when the parts go online, the integration branch just goes on), saves the delivery card, asks the Lead to learn from the milestone and applies the next plan.

A started multi-folder delivery is finished rather than dropped (`deliveryStarted`, read from Git): the project pauses with Git's message and Resume finishes the other folders.

### 8. The operator's uncommitted files

Agents work from commits only. Before each milestone, `judgeOperatorChanges` (`operator_changes.go`) lists the operator's uncommitted changes (`workspace.OperatorChanges`, one `git status` per repository) and asks the Lead with the `OperatorChanges` schema, in a session of its own, because Claude keeps one schema for a whole session:

- real work is committed with the operator's own Git, so their hooks run;
- editor churn is left alone;
- only an unsure case posts one question card.

The same look runs when Git refuses a delivery because of the operator's files (`settleRefusedDelivery`). Real work is committed and the milestone re-applied on top. Leftovers are stashed, delivered around (`deliverAround`) and popped back (`bringBack`). The stash's commit is saved with the delivery, so the next pass after a crash still pops it. Only an unsure case posts the card.

The card lists the files with their state. Its buttons are **Commit**, **Put aside**, **Throw away** and **Leave**. Each runs one Git action (`SaveOperatorChanges` in `workspace/operator_git.go`: `commit`, `stash push`, or `stash push` and `stash drop`), and the delivery then continues by itself. A file's path is its ID everywhere. The card's own ID holds a digest of what its files contain (`FileContents`): "Leave" holds while it stays the same, and "Throw away" does nothing when it changed. Any other refusal from Git goes to the Lead as failed work.

### 9. Online: a merge per finished part

With pushing allowed and an upstream for every folder's checked-out branch, `prepareMilestoneMode` (`publish.go`) lets the milestone's parts go online one by one. The first milestone starts from the fetched upstream, and a later one joins it into the work so far (`milestoneBase`).

`runParts` starts `publish` beside the parts whenever one has finished. Steps that touch the project's state run between two steps of the build (`inTurn`). Projects without a running build publish from the engine's loop while `BranchMode.Left` is set. One pass over a folder (`publishFolder`) repeats these steps until its upstream holds the integration branch's tip:

1. **Look.** `workspace.Publications` fetches the upstream into the object database only, so the operator's remote-tracking refs stay as they are, and compares it with the tip. Git alone decides what is online. Nothing about pull requests is saved.
2. **Tell.** `sayNews` compares the upstream with `refs/agentchat/upstream/<folder>`, the last commit the app told about. The app's own parts are said in the chat, and commits of others go to the Lead.
3. **Take in.** `takeIn` joins the upstream into the integration branch (`workspace.Join`; an agent resolves conflicts) and saves the result as the folder's `Carried` commit. Parts below it stay as they are from then on: they are online or on their way there, so only a new part undoes them.
4. **Merge.** `mergeOnline` pushes the tip to `slop-machine/milestone-<n>-<id>`, submodules first, with a plain push, so only forward. While GitHub's checks run on what is there already (`workspace.Pushed`), newer parts wait for the next pull request. On GitHub, `githubpr.Service` opens the pull request or finds the one that is open, reads the checks of the commit, and merges exactly that commit (`gh pr merge --merge --match-head-commit`). On other hosts the branch is the result, and the app looks every ten minutes whether it was merged.

A failure is a `notOnline`: its text is posted once per milestone, to the Lead when an agent can fix it, and the pass runs again after ten minutes, or after one while checks run. It never holds up the parts or the delivery.

The delivery of such a milestone (`DeliverAsIs`) brings the integration branch's own commits into the operator's folder, not one new commit, so the folder and the upstream have the same history. `joinFolders` joins commits that the operator made meanwhile. `UpdateFolder` (`folder.go`, `POST /api/project/folder`) does the same during a milestone, up to `Carried`. Both ask `platform.ProgramsWriting` (`lsof`) which programs hold files in the folders open for writing: the button names them before it changes anything, and the delivery, which mustn't wait for a forgotten window, names them in its message.

`whereWorkIs` adds to each Lead turn, from Git, which finished parts aren't merged and which the operator's folder lacks.

`gh` runs with `GH_TOKEN` set to the app's GitHub App token from the MCP device sign-in (`server/github_pull_requests.go`). Agents never run `gh` and never see that token.

### 10. Learning

What agents learn goes into the skill library, for every project, and only through the Lead's `save_skill` tool (`skillTool` in `learning.go`). It writes a new skill, gives an existing one a new text, or takes one out of use, and posts the Lead's sentence about it in the chat. Skills published by others keep their text. The Lead uses it in three places:

- in a talk, when the customer gives a tip that holds for other projects;
- while planning, when a part needs a way of working that no skill describes;
- in a `/learn` turn, which the customer can start with a link, a file, a folder or in words. After each milestone `learnFrom` posts that command itself, with the parts' summaries, failed checks, findings and corrections folded in its detail. A milestone of small edits that all went well is skipped. The house skill `learn` says what is worth keeping; without it in the library the app doesn't learn.

The library is tidied when the app starts and when the Lead saves a skill (`tidy` in `library.go`): a learned skill that nobody has used for `unusedFor` (30 days) is archived. A skill's note counts its uses, and the note's date says when the skill was last saved, used or restored. A use is an agent's session that was given the skill, for its role or picked for its work (`addSkillContext`). What the Lead opens in the library itself doesn't count. Merging skills on the same subject is the Lead's work, with `out_of_use`.

A `/learn` turn runs like `/status`, beside the work (`answerOnce` in `one_answer.go`). So does `/approved`, with `read_chat` and `send_collection`: the message with the files is its answer.

## State and ownership

### Who owns what

| Where | What |
| --- | --- |
| Store (`internal/store`) | Projects, channels, the event log (`events`), messages and cards, inbox, settings, attachments (stored as blobs), MCP server definitions, the browser session, and each project's `projectState` as one JSON blob in `project_states`. The UI read models (`project_milestones`, `project_parts`, `project_members`, project status columns) are views the engine writes. |
| `projectState` (`engine.go`) | The engine's only record of a project's work: request, brief, roadmap, current plan, completed part receipts, live attempts, the delivery in progress, branch history, members (folders), controls and the one `Wait`. |
| Git | Everything Git already knows. Whether a milestone is delivered, whether a branch moved, which copies exist (its worktree list), the integration tip, and saved work (archive refs). The app reads these from Git instead of storing them. |
| Files on disk | The work itself, in the operator's folders and committed to their local Git, plus the app's copies and packets under the data folder. The store keeps only references to them. The skill library is only on disk; everything else names a skill by its name. |

### The one Wait

Apart from Stop and Pause (`projectState.Control`), a project waits on one thing: `projectState.Wait`, an `operatorWait`. Its kinds are the constants of `holdKind`:

- `access`: a project setting the operator must allow;
- `personal-skill`: one of the operator's own skills, for the library;
- `operator-changes`: files the operator chose to leave where the delivery goes;
- `paused`: a failure, a provider limit or a full disk. Resume retries.

`parked()` is derived from Stop or Pause, the Wait, or an open card that holds all the work that is left. It is never stored. A pause of a running build, by the operator or the third failure in a row, also turns on its `pauseSwitch` (`controls.go`): no part starts and no agent gets another turn until the build applies what ends the pause, so whoever is still at work then keeps nobody waiting. `Payload.Until` wakes a wait by itself, for example at a provider reset. The start card, Lead questions and the operator-changes question live in their store cards, which are their only record. A blocking question or access card that names parts holds only those (`heldParts` in `questions.go`). There is one access card at a time: a part with the same need joins it (`Payload.Parts`), and one with another need waits (`Payload.Later`) and asks once it is answered. A card without parts holds the whole project (`onHold`), also after the third failure in a row. A setting turned on in the project's settings settles the card, in a running build too. When a new plan has none of the parts an access card is for, the card closes (`dropCard`).

### Restart recovery

There is no journal to replay. On start:

- `Run` resets worker presence;
- `reconcileCleanup` runs (see Worker copies);
- the loop wakes once.

Each project then carries on from its saved state:

- pending operator messages are still pending;
- a project whose start card was never posted gets it written again (`prepareStart`);
- a part's copy keeps the commits its worker already made, and the next attempt continues there. A check the app was stopped in is undone first (`UndoCheck`);
- `syncIntegration` re-aligns integration refs with the saved receipts;
- a delivery in progress resumes, and Git says which folders already have it;
- put-aside files are popped back first.

Lead and worker channels don't survive a restart. They reopen fresh.

### The app reads only what it writes

- `store.Open` creates a new database at `schemaVersion` and refuses a database at any other version, with one error that names the file (`store.create`). There are no migrations. Everything that belongs to a project refers to it with `ON DELETE CASCADE`, so removing the project deletes it.
- Nothing reads older layouts of state, waits or copies.

## Worker copies

Every part works in its own copy under `worktrees/`. The code is in `workspace/worktree.go`, `work.go` and `copies.go`.

- **A copy is a `git worktree`** of the operator's repository, at a commit and on no branch (`PrepareFolders`). Git lists the copies, keeps their commits safe from `git gc`, and gives them the repository's settings and LFS files. They hold no branch, so the operator can switch to any of theirs.
- **Folders side by side.** All folders of a project come along in one folder, `worktree-<random>/`, laid out as the operator has them (`CompositeLayout`), so a relative path from one to another works. The part changes the first; the others are read-only (`Worktree.Siblings`).
- **Submodules.** A part gets only the submodules it needs, each a worktree of the submodule's own repository (`MaterializeSubmodules`). `Commit` refuses changes in one the part may only read. Each changed submodule repository holds a pin, `refs/agentchat/submodules/<id>`, for the commit the parent records (`submodule_pins.go`). Nested submodules are not supported.
- **Git LFS.** After checkout, `git lfs dedup` turns the large files into copy-on-write clones of the operator's LFS store where the disk supports it.
- **Ignored folders.** A part's seed folders are copied into the copy with copy-on-write where the disk supports it (`clone_*.go`).
- **Cleanup.** A finished part's copy goes at once (`finishPart`), except that of a part no other part depends on: its check may run there again right before the delivery. The copy a merge conflict was resolved in goes with the resolution, and a new plan's `applyRevision` lists the copies it has no use for (`projectState.left`), which `runParts` removes once their workers have stopped. The work doesn't wait while such a copy is deleted (`dropCopy`); a large one takes many seconds. What is still left, such as after a crash, `flushCleanup` removes when none of the project's parts runs. A worker's unsaved work is first saved on an archive ref, `refs/agentchat/archives/<project>/<copy>`, in the operator's repository and in each submodule's. The file `.agentchat-work` beside a copy says that it holds work, until the work is combined (`Finish`). Then the folder moves out of the way in one step and `git worktree remove` takes it off Git's list. A project's package cache goes with its last copy.
- **The startup sweep.** At engine start and after a clean stop, `reconcileCleanup` runs `flushCleanup` for every project and then `CleanLeftovers`. That removes everything else under `worktrees/`, such as copies of removed projects, which are archived the same way: `.agentchat-work` names their repositories. A copy whose repository Git can't reach stays, and the log names it. `checkscratch.Owner` removes the leftover `/tmp/ac-<hash>-*` folders. The sweep never touches the operator's files, worktrees or branches.

## Sandboxing

### CLI sandboxes

- **Codex workers** run with `workspaceWrite`. They can write only to the copy and the turn's private home and tmp. Network is on for workers, and `/tmp` and `$TMPDIR` are excluded (`runner/codex.go`). Codex would trust a worktree of a repository the operator trusts and load `.codex/config.toml` from it, which an agent can change, so the app opens each copy as untrusted.
- **Codex leads and replies** are `readOnly`.
- **Claude workers** get Claude Code's own sandbox (`runner/claude.go`):
  - `failIfUnavailable`, with unsandboxed commands off;
  - writes allowed only in the turn's private folders, of which its file tools open `$TMPDIR`, where its commands leave pictures (`--add-dir`);
  - `denyWrite` on `.git`, `.claude`, the operator's Git data (`SessionOptions.GitData`) and the read-only roots;
  - `allowLocalBinding`, so a server they start can listen on localhost, where a browser's MCP server reaches it. Codex allows that with the network;
  - Edit rules limited to the copy.
- **Claude leads** get only `Read`, `Glob` and `Grep` in the project's folders, except its `.env` files, plus web search and the app's MCP connection when those are on. They get no shell.

What a worker leaves running ends with its session at the latest. A command of Claude's ends its own process group (`endLeftovers` in `claude_shell_scratch.go`), and Claude's background tasks end with Claude. For Codex, `session.Close` sends `thread/backgroundTerminals/clean`. A program that starts a session of its own isn't covered.

Both CLIs start without the operator's local settings:

- Codex runs `app-server` with plugins, hooks, apps and memories off, and without the user's own `notify` program, which would run after every agent's turn. Each thread's settings turn off its list of the skills on the computer and its bundled skills.
- Claude runs with `--restricted --setting-sources "" --strict-mcp-config --disable-slash-commands --permission-mode dontAsk` and auto memory off.

### Checks

Checks run through `codex sandbox` with a permission profile written for each run (`internal/checks`). The profile:

- lets the run read the computer except the home folder, apart from the toolchains `PATH` runs from there and the operator's Git data for its copy, which package managers and version scripts read (`Worktree.GitData`);
- lets it write only its copy, its scratch folder, its TMPDIR and the project's package cache.

A link in the home folder gets no rule: what it leads to is judged by its own place, and on Linux Codex's sandbox (`bubblewrap`) doesn't start with a rule for a link.

On Windows that profile would need an administrator's setup of Codex's sandbox, so these runs get the write fence instead (see below) and can read the home folder.

Each run gets a private home unless the project has **Use my home folder** on. Every command and check takes this switch and the one below as they are when it starts (`currentAccess`), so an Allow counts for the agents that are already at work. An agent's own sandboxed shell keeps the home its session began with. The run's environment is that home, its TMPDIR, the cache variables, and the operator's `PATH` and locale. As in the agents' own commands, Git settings in it make a push to a server fail (`checkscratch.Env`).

### Outside the sandbox

With a project's **Run outside the sandbox** switch on:

- checks run on the host;
- workers of both providers get the app's `run_host_command` tool (`project/worker_host_command.go`). Codex workers keep their sandboxed shell beside it. Claude workers get no `Bash`, so there is one way out of the sandbox and it works the same on every OS. The Tester and the Reviewer get the tool too and keep their sandboxed shell, which a server they look at has to keep running in; on Windows Claude has no sandboxed shell.

A worker's command uses the turn's own home and TMPDIR and the project's package cache, so its next commands find the files. Every outside command is authorized again against the project's current settings just before it runs.

### Programs the app installs

A part names a program the computer doesn't have in `access_needs`, with access `program`. The Lead finds the name with its `find_programs` tool, and `validatePrograms` refuses a plan with one the app can't install. The start card lists them, and Start is the yes to exactly those; a later milestone asks on one access card for all of its unfinished parts (`missingPrograms`). `runPart` installs them just before the worker starts. A failed installation goes to the Lead like a failed part.

`internal/tools` has mise do it. The app downloads the pinned release, checked against its checksum, when the first program is asked about. mise runs behind the write fence with only `tools/` to write to, sees none of the operator's own settings, and takes only names from its own list, from sources with ready-made, checksummed programs. The yes is kept in memory: after a restart before the installation, the card asks again.

The installed programs come first on the app's own `PATH`, and every session, command and check that starts afterwards gets it from there. Checks in the sandbox can read `tools/`.

### The write fence

Every command outside the sandbox starts through `fence.Apply` (`internal/fence`), called in `checks.launch` for agents' commands and in `internal/tools` for mise and for asking a program its version. The operating system then refuses writes outside the folders the run was given, for the command and everything it starts:

- **macOS**: Seatbelt, through `sandbox-exec` with a profile that allows everything but writing. It also refuses Apple events, opening apps, changing settings and signals to other programs, because each makes something outside the fence act.
- **Linux**: Landlock. The app starts its own binary with `--slop-machine-internal-fence`, which limits itself and then becomes the command. It needs ABI 3 (Linux 6.2).
- **Windows**: a token at low integrity, and a low label on the run's folders.

Without a working fence the command doesn't start. There is no fallback and no list of forbidden commands: don't add one.

The shared `/tmp` stays open for adding files, because tools such as Unity and .NET use fixed names there. macOS refuses to remove what was there when the command started, except a socket nobody listens on, which a tool must remove to start again. It also refuses to remove or move the run's folders themselves, and `fence.Folder` refuses one that has become a link: either would open another folder to the next run. Landlock can't tell old from new, so on Linux nothing in `/tmp` can be removed.

The operator's cache folder is open too (`checks.launch`): programs such as Unity's editor log errors, which fail their own tests, when they can't keep their caches.

.NET builds share a compiler server, found by a fixed name in `/tmp`. Started inside a fence it would serve other copies and the operator's own builds, and be refused their files. So checks and commands get `UseSharedCompilation=false` and `MSBUILDDISABLENODEREUSE=1`. Unity asks for the server whatever those say, so on macOS the fence refuses that server's locks in .NET's `global` folders in `/tmp`, and the compiler then works alone. The locks of other .NET programs are allowed: the licence service of Unity's editor doesn't start without one.

The fence covers what the app starts itself. Codex workers' own shell runs in Codex's sandbox, which on Windows doesn't stop deletes outside the copy. README "Commands outside the sandbox" lists what else the fence doesn't cover.

`platform.Group` ends a command together with everything it started: a process group on macOS and Linux, a job object on Windows. A program that starts a session of its own leaves the group; it stays behind the fence.

On Windows the app's own binary is also the shell (`internal/shell`), through the interpreter of `mvdan.cc/sh`. The shell Git for Windows brings can't start at low integrity.

### Git in a copy

Only the app runs `git` and `gh`. The prompts and the `run_host_command` tool say so, and the operating system backs it: Git's data for a copy is in the operator's repository, in `.git/worktrees/<name>`, and no agent's command can write there. Claude refuses an agent's `git` and `gh` commands (`Bash` deny rules), its sandbox denies writing that data by name, and Codex's sandbox, the check sandbox and the write fence allow writing only in the copy. In the copy, `.git` is a one-line file that names it. It is there for build tools that ask Git for a version, so reading works, while a commit, a stash, a moved branch or a changed setting is refused.

A command can still replace that file with a repository of its own, whose settings could name programs. The app's Git doesn't read it (`Manager.gitIn`), but the agents' CLIs look at Git in the copy themselves, outside any fence: Codex runs `git status` as a turn starts. So the app writes the file again, in the copy and in each submodule in it, before every turn and after every command outside the sandbox (`PointGit`). A tool can also make a second repository inside a copy, whose files Git would not commit. Workers are told to set such tools up without Git, and `run_check` refuses a copy that holds one and says so (`Commit`), so the worker puts it right in the same turn. When a copy is cleaned up, the files of such a repository aren't saved.

When you add code that works in a copy:

- Run Git through `gitIn`. Where Git would look into a submodule, pass `--ignore-submodules`: it would use the `.git` there.
- Write through `copyPath` or an `os.Root` of the copy, and delete through `checkscratch.RemoveAll`. None follows a link out of the folder.
- Don't trust that a submodule's folder is one: `Manager.intact` says whether a command put a link there.

A program that detached itself from its command can still change the copy during these steps. The deletes and copies are safe from that; a CLI's own Git isn't.

Git in a copy still follows the operator's settings, such as filters and signing. A filter that names a script in the project runs the copy's version of it, outside the fence. It runs no hooks and no file watcher, because settings such as `core.hooksPath = .husky` name programs inside the project (`ownPrograms`).

### Per-run TMPDIR

Every check run and every writable agent turn gets its own folder under `/tmp/ac-<owner>…` (`checkscratch.NewTemp`). The path is kept short so Unix socket paths fit. For an agent turn it holds `home/` and `tmp/` (`runner/scratch.go`).

How each provider gets it:

- Codex gets it through `shell_environment_policy`;
- Claude gets it through `CLAUDE_ENV_FILE`.

The folder is emptied after each turn and removed with the channel. What package managers download goes to the project's package cache instead, which the worker's check uses too.

## Providers and the runner

`runner.Router` (`runner/router.go`) is the one `Runner` the engine sees. On each `Open` it resolves the provider and model through `providerRuntime.resolve` (`cmd/slop-machine/providers.go`, `provider_cost.go`). Then it opens:

- a **Codex** thread on one long-running `codex app-server --listen stdio://` process (JSON-RPC in `runner/wire.go`: `thread/start`, `turn/start`, steering and interrupts);
- or a **Claude** `claude -p --input-format stream-json --output-format stream-json` process per channel (`runner/claude.go`, `claude_stream.go`).

A `Turn` streams activity, the final answer and exactly one end event, with an outcome: completed, interrupted, stalled, limited, failed or disconnected. A turn that sends nothing for the stall window is interrupted (`stall.go`).

### Schemas

The structured answers use the JSON schemas in `contract/schemas` (`Intake`, `LeadTurn`, `WorkerReport`, `OperatorChanges`, `Answer`, `Tester`, `Reviewer`), embedded by `embed.go` and loaded in `project.New`. Codex receives the schema as `outputSchema` and Claude as `--json-schema`.

The engine validates the relationships between fields itself, and `askValid` sends the reason back when it rejects a result. To change a contract, change its schema, its Go type and its prompt in `prompts/` together (see `contract/schemas/README.md`).

### Cost profiles

There are three profiles: Budget, Balanced and All-in. Each sets the allowed models, the most effort for parts, the Lead model and effort, and the small-edit model.

- `internal/costprofile` applies a profile, with the operator's choices, to the models the CLIs offer now (`New`). `Policy.Check` is the one rule for whether a model may run at an effort: the engine asks it about a plan (`validatePlanCost`), and `provider_cost.go` when a turn starts.
- The CLIs report the models and their efforts. The one thing the app knows about a model itself is which families are small (`smallFamilies`): they do small edits, and are in Budget. Claude's models are the names that always mean the newest of a line, such as `opus`.
- Planning turns get the allowed models with the remaining usage as guidance (`project/cost.go`), and pick each part's model by fit.
- No provider is a default or a fallback.
- An automatic Lead never runs on a small model, on any profile. Among the models that fit, the provider with the most usage left gets the turn.

### Usage and reserves

- **Codex usage** comes from the app-server's `account/rateLimits/read`. The model list comes from `model/list`, and the sign-in state from `account/read`.
- **Claude usage** comes from Claude Code's `get_usage` control request. The models and the sign-in state come from its answer to `initialize`. `Claude.Account` sends both to a short-lived process, without a model turn.
- `provider_accounts.go` reads both CLIs' answers. `providerRuntime.monitor` asks again every minute, and `resetAt` when a provider hits a limit.
- A reading counts for five minutes, and until one of its windows resets. After that the usage is unknown and shown as last seen. Offline, Claude Code repeats its last reading, so the reading's own time counts.

At or below a provider's reserve, `usable` refuses new worker turns on that provider. The reserve never stops the Lead. A used-up account gets no new turn at all.

A worker that hits a limit runs again on the other provider when **Switch workers on limit** is on (`switchProvider`). Otherwise, or when both are out, the project waits until the first reported reset (`provider_wait.go`), or until the usage of one is back earlier, such as after a change of plan (`wakeEarly`, every minute).

Image generation is a Codex-only capability (`runner/codex_image.go`), and only one of the ways to a picture: how it is made is the agent's choice, also in a part with `image: true`, and the house skill `make-pictures` says what each way is good for. A Codex worker can generate in its own session. When the project may use a Codex model (`canDraw`), the Lead and the other workers get the app's `make_picture` (`picture.go`). `draw` opens an image worker, with instructions of its own (`prompts/picture.md`), in a temporary folder with copies of the reference pictures. That one generates or draws with code, and the tool saves the result in the folder of the agent that asked. What the runner saw being generated counts also when the report doesn't list it. The image worker takes no worker place, because the agent that waits for it holds one.

## Skills

- **The library.** `internal/skills` keeps each skill as one folder, `skills/<name>/`, and the name is its only identity. `.agentchat.json` in the folder says where the current files came from and whether the skill is archived. A new skill with an existing name replaces the folder. `go.yaml.in/yaml` reads the header of `SKILL.md`.
- **Built-in skills** are embedded from `seed/skills` (`seed/PROVENANCE.md`) and written at every start, so they follow the build. One that an upload, a copy or an agent replaced stays as it is. Agents never edit the pstack skills (MIT, pinned to one commit).
- **Uploads** are a zip, a folder or a single `SKILL.md`.
- **Local skills.** **Scan this computer** copies from `~/.agents/skills`, `~/.codex/skills`, `~/.claude/skills` and plugin folders (`local.go`). When a name is in more than one, the first folder wins.
- **Personal skills.** When a plan names one of the operator's own skills, its parts wait (`personal-skill`) for **Allow**, which copies the skill, or **Deny**, which takes it off the parts (`project/skills.go`).

### How skills reach the providers

Neither CLI loads skills by itself: Claude Code starts with `--restricted` and `--disable-slash-commands`, and every Codex thread with `skills.include_instructions` and `skills.bundled.enabled` off (`runner/codex.go`). `addSkillContext` (`project/skills.go`) adds the skills to a turn's instructions:

- The Lead chooses skills for others, so it gets the name and description of every active skill.
- A worker gets the paths of the skills picked for its part, with the instruction to read and follow them.
- Each role has skills it opens when they apply (`roleSkills`). `web-pictures` tells workers, the Reviewer and the Tester which browser starts inside the sandbox. `web-videos` tells workers how to download a linked video and look through its pictures. `make-pictures` tells workers and the Lead the ways to make a picture, what each is good for, and how to describe one that is generated.

The library folder is a read root, and the agent opens the files with its own read tools.

## The MCP proxy and credentials

### The MCP proxy

`internal/mcpproxy` is the only MCP server agents talk to. It is served at `/api/mcp/proxy`.

- `Proxy.Open` makes one session per channel with a random bearer token.
- The runner gives that token to Claude in a private file (`privateConfig` in `runner/mcp_proxy.go`), and to Codex as its one `mcp_servers` entry. The private files are in the data folder's `private`, which Claude's own tools and sandboxed commands and checks can't read. Each start removes the ones a crash left. All of the operator's own Codex servers are disabled for the thread (`codex_mcp.go`).
- The session serves the app's internal tools (`mcpproxy.Internal`: `run_check`, `get_finished_work`, `run_host_command`, `post_message`, `read_chat`, `read_history`, `send_collection`, `save_skill`, `find_programs`, `note_finding`, `make_picture`). `openMCP` tells each of them where the calling agent works (`workplace`).
- It forwards `tools/list` and `tools/call` to the operator's servers that are switched on for that role in that project (`project/mcp.go`).
- All servers start side by side and get 15 seconds to list their tools. One that doesn't answer in time is left out, and the agent has the app's tools and the other servers' (`Session.refresh`).
- A session that closes ends its open calls first, because a server may never answer one.
- On GitHub's MCP host, only read-only tools are offered.
- A tool description or answer that contains a stored secret is withheld.

### Credentials

MCP secrets and OAuth tokens, including the GitHub App sign-in, live in the system credential store through `zalando/go-keyring` (`internal/credential`: `system.go`, `vault.go`). Each server has one fixed name there, made from the data folder and the server's ID. A new value overwrites the old one, and it goes with the server. A long value is split into pieces, because Windows limits their length. The database keeps only which keys a server has and whether it is signed in.

- Secrets are written before the row that names them, so a refused write changes nothing.
- When the credential store is locked, the MCP routes return 503, also for removing a server with a secret.
- Where there is no credential store, saving secrets fails.
- OAuth and GitHub device sign-in are in `server/mcp_oauth.go` and `mcp_device.go`.

The app never handles provider logins. Each CLI uses its own sign-in.

## The server and the web UI

### Sessions

`Server.LaunchURL` mints a one-time token (valid for 2 minutes) in the `#t=` fragment. `POST /api/session` exchanges it for an HttpOnly, SameSite=Strict cookie, stored hashed (`browser_session`) and valid for 24 hours. The running app never hands a link to another program: a second start gets back only whether the browser opened. It must first write `.open-request` in the data folder, which a command behind the write fence can't do. Such a command could otherwise ask for a link and read it from the browser's arguments.

Every route checks the host and the session, and every write checks `Origin`. Routes are registered in `server.routes`. The rules for each route are in `contract/api.md`.

### The event stream

Store writes append to the `events` table with a sequence number and wake the readers (`EventsChanged`).

- `GET /api/snapshot` returns everything at one sequence.
- `GET /api/events` streams sequenced events from there over SSE, plus `activity` lines and `usage`, which aren't sequenced (`streamEvents`). The page (`App.tsx`) draws once for everything that arrives together, and marks an open chat as read once for each new message, not for each event: being read is an event too.
- A cursor ahead of the log, or with a gap, gets `resync`.
- A page that connects again looks whether the app now serves another build of it (`renewPage` in `http-engine.ts`). If so it reloads itself, once no text is typed, no file attached and no picture open.
- The line under a chat (`store/activity.go`) is in memory only. Each agent at work has one `ActivityHandle` for the project chat and its part's thread. It shows the step that has run longest and since when: what the agent says a `run_host_command` does (`doing`), the check, a connected tool, or what the provider reports (`showStep`). Of several agents, the project chat shows the one that has been at the same step the longest, and how many more are at work; the **Now** tab shows each part's own.

### Where the UI code lives

- `web/src/main.tsx` renders `ui/App.tsx`.
- `web/src/http-engine.ts` handles the session, the API calls and the event stream.
- `web/src/store.ts` reduces events into state.
- `web/src/contract.ts` holds the wire types. Keep it in step with `contract/api.md` and the Go types.
- The screens are in `web/src/ui`: `Sidebar`, `Chat`, `Message`, `Composer`, `Thread`, `Live` (the right panel), `Settings`, `Mcp`, the `Project*` settings panels, `FolderBrowser` and `Overlays`.
- Pure helpers (`cards.ts`, `draft.ts` and others) are tested in `web/src/test` with `node --test`.
- Styles are in `web/src/styles`.

### Other packages

- `internal/launch` runs **Open project** and **Run project**.
- `internal/update` reads the public release list and never installs anything.
- `internal/platform` covers start on login, keep awake, free disk space (`AdmitWork`), file locks and process groups, for each OS.
- `packaging/macos` is the Mac app around the program (`make app`). The Finder starts its script `open`, which gives the program the `PATH` of the operator's shell and ends. The program runs on its own then, so opening the app again is a second start. The login entry starts the program itself and names the app's bundle ID, which `Info.plist` and `login_darwin.go` share, so macOS can show the app's name and icon.
- `packaging/linux` is the download for Linux (`make tarball`): a plain folder, because an AppImage runs from another temporary folder each time, and the login entry and the second start need one place. Its script `open` does what the one on macOS does, and writes the applications menu's entry with the folder it is in. `.github/workflows/linux.yml` tests, builds and packs it for amd64 and arm64 on the oldest Ubuntu GitHub has, and `smoke-test` there opens the packed one from its folder, the menu and the login entry.
- `packaging/windows` is the logo and the smoke test of the Windows download (`make app` there). The program is linked without a console, or a window would open with it. So it joins a hidden one, and what it starts opens no windows either (`platform.HiddenConsole`). `.github/workflows/windows.yml` runs all tests on Windows, builds the download and tries it.
- `internal/gittest` makes real repositories for tests, and `internal/shell/shelltest` makes programs out of shell scripts.

## Rules for changes

- **No backwards-compatibility code.** The app reads only what this version writes. A database at another version is refused at startup, and saved state is read only in its current shape. A change may change saved formats freely; bump `schemaVersion` when the tables or the saved state change. Write no upgrade code, legacy flags or readers for old state, old clients or old copy layouts.
- **No edge-case patches.** If a situation needs special-case code, the design is wrong. Make the case ordinary, or let Git, the host or the agent decide. A second special case in one area means that area gets redesigned.
- **Only the app runs Git.** No agent runs `git` or `gh`, for any reason. When an agent needs something from Git, the app fetches it and puts it in the turn's input.
- **Agents judge.** Don't write Go code for a judgment the Lead can make, such as what a file is, whether to commit it, or which folder is meant. Give the Lead the facts and a schema field instead.
- **Cross-platform only.** Every feature works the same on macOS, Linux and Windows. Write no project-, tool- or OS-specific rules (for example for Unity or one OS's dialogs) in app code. Use in-app equivalents instead of native OS features.
- **Use the existing tools.** Git does what Git does, run as the operator would run it. Use `gh` for GitHub, the CLIs' own sandboxes, schemas and usage commands, and the system keychain. Local Git is required. Every feature works with no remote or any remote, and GitHub's API is used only when the remote is GitHub.
- **Tests cover the app's own behaviour.** Test through the public interface, with expected values taken from the requirement. Never test Git, the CLIs, the harness or the OS, and never break app code to test the tests. Delete tests that only pin removed internals. Run the affected packages before every commit, and the full `make test` once per task.
- **Subtract before you add.** Delete the old path in the same change that adds the new one. Unless the task names it, don't add a hold kind, a saved `projectState` field, a guard or a compatibility path. Derive from Git or the store instead.
- **The structure ratchet.** `go test ./internal/structure` measures:
  - the Go lines in `internal/project` and `internal/workspace`;
  - the `projectState` fields;
  - the hold kinds;
  - stored Parked writes;
  - compatibility markers;
  - `Draft` mentions.

  It compares them with `internal/structure/baseline.json`. A number above the baseline fails. A number below it also fails until you lower the baseline in the same commit; the failure names the new value. Only the Go lines have room: they may grow by up to 1,000 (`room`), for fixes and features. Identifiers in `gone` may never return. Raise a number only when the task truly needs it, and only by the minimum.

  To re-measure, run `STRUCTURE_WRITE=/tmp/measured.json go test ./internal/structure` and copy the `metrics` it writes into `baseline.json`. Keep the `gone` list.
- **Docs change with the feature.** `README.md` lists every user-facing feature and `contract/api.md` every route, event and type. Update them in the same commit as the change. Do the same for this file when the architecture changes.
- **Commits.** Each commit has one purpose, every changed file and passing tests.
