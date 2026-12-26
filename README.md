<img src="web/src/logo.svg" width="96" alt="">

# Slop Machine

Slop Machine is a local app for macOS, Linux and Windows. You say in a chat what you want built. Codex and Claude agents plan the work, build it in your project folders, check it, and commit it to your local Git. One program serves the app in your browser. It listens only on your own computer.

## Requirements

- Git 2.40 or newer. Every project is a local Git repository. A remote is optional, and any host works: GitHub, GitLab, Bitbucket or another. Slop Machine runs Git with your own Git setup: your name and email, your hooks, your SSH agent and your credential helpers.
- [Git LFS](https://git-lfs.com), if a repository keeps large files with it. Run `git lfs install` once, as you would to work by hand.
- Codex CLI 0.177.1 or newer on the `PATH` the app starts with. The app also uses Codex's sandbox for checks.
- Claude Code 2.1.353 or newer, if you want Claude agents. Its sandbox doesn't run on Windows, so Claude workers there need **Run outside the sandbox** (see [project settings](#access-cards-and-project-settings)). Install it there with `irm https://claude.ai/install.ps1 | iex` in PowerShell: the one from npm can't take an agent's long instructions on Windows.
- On Linux, `bubblewrap` and `socat` from your package manager, which the CLIs' sandboxes use. Ubuntu 24.04 also needs a [permission for them](#on-linux).
- The [GitHub CLI](https://cli.github.com) (`gh`), for GitHub pull requests. Slop Machine runs it with its own GitHub sign-in, not yours (see [Branches, pushing and pull requests](#branches-pushing-and-pull-requests)).
- Programs your projects need, such as Node.js or Godot, can be missing: Slop Machine installs many of them itself, once you allow it (see [Missing programs](#missing-programs)). Others, such as Unity, you install yourself.

Sign in through each provider's own CLI. Slop Machine shows a missing or outdated CLI at startup and in **Settings** > **Providers & limits**. When agents can't start, the chat still works.

## Build and start

To build Slop Machine you also need Go 1.26 or newer with cgo, a C compiler (on macOS, the command-line build tools), Node.js and npm.

```sh
npm --prefix web ci
make build
./bin/slop-machine
```

The app opens in your browser with a one-time sign-in link. Starting it a second time makes the copy that is already running open your browser with a new link. When you start another version, or the same one from another folder, the running one quits and the one you opened takes over. **Settings** > **App & storage** > **Quit Slop Machine** ends it.

On a Mac, `make app` then packs that build as `bin/Slop Machine.app`. Move it to your Applications folder and open it like any other app. It runs in the background, without a window or an icon in the Dock, and writes what it has to say to `~/Library/Logs/Slop Machine.log`. `make app SIGN="Developer ID Application: …"` signs it with your own certificate.

On Linux, `make tarball` packs that build as `bin/slop-machine-<version>-linux-<amd64 or arm64>.tar.gz` (see [On Linux](#on-linux)).

On Windows, `make app` builds `bin/Slop Machine.exe`, one file that you can put anywhere and open with a double-click, and packs it as `bin/slop-machine-<version>-windows-amd64.zip`. Run it in Git Bash, with `gcc` and `make` from MinGW-w64 on the `PATH`. The app runs in the background, without a window, and writes what it has to say to `%LOCALAPPDATA%\Slop Machine.log`, unless you send its output somewhere else. The program isn't signed, so Windows warns when you first open one you downloaded: choose **More info**, then **Run anyway**. Quit the app before you put a new version in its place.

`make build` takes its version from the exact Git tag when it matches `vMAJOR.MINOR.PATCH`. To set one, run `make build VERSION=v1.0.0`. Other builds show "development build" under **Settings** > **About**. `make test` runs all tests.

Options:

- `--no-browser` prints the one-time link instead of opening a browser. If Slop Machine is already running, it only says so: for a new link, start it without `--no-browser`, or restart the running copy.
- `--enable-agent-runs=false` opens the chat without starting agents.
- `--data-dir /absolute/path` keeps a separate profile.

`make debug` builds the same app with a log of everything it does, for finding faults: see [Debugging](ARCHITECTURE.md#debugging). The normal build has none of that.

`make build-service` builds a development binary without the browser app. Agents stay off in it unless you add `--enable-agent-runs`.

Slop Machine keeps its data in a `SlopMachine` folder in your user settings folder (`~/Library/Application Support/SlopMachine` on macOS, `~/.config/SlopMachine` on Linux, `%APPDATA%\SlopMachine` on Windows), or in the `--data-dir` folder. Slop Machine reads only data this version wrote: it stops on a database from any other version and names the file, so move that folder aside and start again. While a part is being built, Claude Code also keeps its worker's session in its own folder (`~/.claude`), so that after you close and reopen the app the worker goes on where it was. The app deletes it with the worker's copy.

### On Linux

Unpack the download where you want to keep it, and run `open` in its `slop-machine` folder: right-click it and choose **Run as a Program**, or type `./open` in a terminal. From then on Slop Machine is in your applications menu. It runs in the background and writes what it has to say to `~/.local/state/slop-machine.log`. For a new version, unpack that one and run its `open`: the menu then leads there, and you can delete the old folder.

The download needs glibc 2.34 or newer, which Ubuntu 22.04, Debian 12, Fedora 35 and later ones have. The Git that comes with Ubuntu 22.04 and Debian 12 is too old, so install a newer one there. Commands outside the sandbox and the programs Slop Machine installs need Linux 6.2 or newer.

Ubuntu 24.04 refuses the sandboxes until you allow them, once, in a terminal. Without that every check in the sandbox fails with "setting up uid map: Permission denied".

```sh
sudo apt install bubblewrap socat apparmor-profiles
sudo install -m 0644 /usr/share/apparmor/extra-profiles/bwrap-userns-restrict /etc/apparmor.d/
sudo apparmor_parser -r /etc/apparmor.d/bwrap-userns-restrict
```

## The app at a glance

The sidebar has the **Shop**, the **Inbox**, your projects, and **Search everything** (⌘K or Ctrl+K).

- The **Shop** is where you ask for new work. Its right side shows each provider's remaining usage.
- The **Inbox** shows a number for what is new and for every question you haven't answered yet. It has three groups: **Needs you** (open questions), **Mentions and deliveries**, and **Done**. When an agent needs your word, such as an OK on a picture, its message has buttons and stays under **Needs you** until you press one, react with an emoji or reply.
- Each project has a chat with a status dot and unread and mention counts.
- A message's number in a text, such as #12, takes you to that message. Search finds it by its number too. It covers messages, cards, file names and commits. You can limit it to one project.

## The Shop

Tell the Shop what you want in your own words. You don't need paths or special phrases. The Shop finds out where your message goes:

- **Something new.** It opens a project with its own chat, in a new folder in your projects folder. The default projects folder is `~/Slop Machine Projects`; change it in **Settings** > **General**.
- **Work in a project you already have.** It passes your message to that project's lead.
- **A folder Slop Machine doesn't know yet.** Write its path, and the Shop opens a project there. The folder can be anywhere in a Git repository; the project uses the repository's top folder.
- **A change to something that exists, but it isn't clear which.** It asks which project or folder you mean. Pick a project, use **Choose folder**, or answer in your own words ("the game one").
- **A picture only.** It makes the image and posts it (see [Images](#images)).
- **A question.** It answers in the Shop, and no project is made.

Your folder doesn't need to be committed first. See [Your uncommitted files](#your-uncommitted-files).

## Starting a project

Every project starts with one card, and nothing is built before you say yes to it. The card says:

- what the lead understood, with the problem behind it;
- what is already there, for a project you had before. The lead reads through it first, without changing anything;
- what it would add, what you'll get first, and what it assumes;
- which missing programs the app installs when you press **Start** (see [Missing programs](#missing-programs));
- where the project goes. **Change** puts a new project in another new folder.

If something is wrong, write it in the project's chat. You get a new card, and the old one says it was replaced. The first plan is made with the card, so work begins as soon as you press **Start** or tell the lead to go ahead. After that, new requests in the project need no OK: the lead says what it understood and carries on.

When your request could mean different things and the lead isn't sure, it asks first: two or three meanings, each with how to tell it apart. Pick one, or say it in your own words. What you press on a card shows on that card, not as a message of yours. During a project, only the work that depends on your answer waits.

For a project you had before, a **Tester** starts its local version in a copy of its own meanwhile and uses it the way a customer would. It is told to look and click only, and never to delete, pay for or send anything. It tells the lead in the chat what is broken or confusing, and the lead puts what matters on the card, or on a new one when the first is already there. Nothing waits for the Tester. It has 20 minutes and then finishes up, and what it started and its copy go when it ends. When there is nothing to start or it can't, it says so. When it needed a program the sandbox refuses, such as Unity, it tries again once you have allowed that for the project. To let it see the pages of a website, see [A browser for the agents](#a-browser-for-the-agents).

## Projects and several folders

The dot beside a project is teal while it runs, green when it is done, amber when it is paused or waiting, and red when it is blocked.

The project header shows the current milestone, **Open project** or **Run project**, **Pause**, **Stop** or **Resume**, **Pins**, **Settings** and **Search**. From **Pause** on they are icons, with the label on hover. **Pins** lists the pinned messages whole, newest first, with their pictures, videos and cards. Point at one to jump to it in the chat, however far back it is, or to unpin it. The right panel has four tabs:

- **Now**: the status, how far the current milestone is, the questions that wait for you, and everyone at work, with what they are doing, for how many minutes, and on which model. Point at a row to read all of it. Click a question to go to it, or a part to open its thread.
- **Plan**: the milestones, each with a short name. Open one to see what it delivers and its parts: stopped, in progress, up next, done and dropped, with the worker, the folder in a multi-folder project and, until the part is done, the latest note; its model shows on hover.
- **Rules**: what you decided for all work on the project. The Lead writes down the rules you tell it in the chat, and you can add, change or remove one here. Every agent gets them with its work, and the ones at work hear of a change at once.
- **Files**: every file attached in the project, newest first. Pictures and other files have pages of their own. In an open picture, the arrows go on through all of them, from page to page.

Each part has its own thread with its requirements, check, skills, agent and copy.

A project can span several Git repositories. Add or remove folders in the project settings, while no milestone is running. One repository belongs to one project at a time. Each part of a plan says which folder it changes, and its line in the **Plan** tab names that folder.

## Milestones

The lead splits the work into milestones, smallest useful version first, and runs them one after another without waiting for you. When workers are free for five minutes while a lot still waits, the app tells the lead, and it plans what can start now, also from a later milestone.

Plan cards show the parts and their states. When this milestone's parts change, a card shows which are new, dropped or go on. What changes in a later milestone, the lead tells you.

## Lead, workers and the chat

The lead plans, reviews every milestone and answers you. It can look in the project's folders at any time, but not change them. Workers build one part each, each in its own copy of the project. Up to **Worker limit** workers (default 4) run at the same time across all projects. Their short commands start at once. Long ones, such as builds and full tests, take turns when the computer is busy, and the line under the chat says so.

The lead picks the model and effort for each part within the project's cost profile. The panel on the right shows them for every agent. Small edits, such as another text or colour, use the small-edit model at low effort. A part can also name up to three skills, an MCP server it needs, and ignored folders to copy into the worker's copy, such as build caches. Project settings show those folders under "Worker copies start with".

When a worker has finished a part, the **Reviewer** tries it out in the worker's copy before it counts as done. It is a model of the other provider when that one can work now, otherwise another model of the same provider, otherwise the same model in a session of its own. If the project has a design, such as a mock-up, a style guide or a drawing, the worker shows you its result beside it, and the Reviewer compares the two as well. You see what it finds in the chat, in plain words, and the worker fixes it and answers there. Then the Reviewer looks once more, and the lead decides about anything still open when it reviews the milestone. A Reviewer that finds nothing writes nothing, and one that can't work holds nothing up. When you stop the project during a review, **Resume** starts with that review. The lead leaves it out for a small request, where the automatic check is enough.

### The project chat

Everyone writes in one chat, and you see all of it. "Worker 1 → Worker 2" shows who a message is for.

- Write without a tag and the lead answers right away, also while the workers build and, when it runs on Claude, while it works on a big plan. It changes the work only when your message calls for it. A small correction reaches the workers it concerns at once. When you change direction, only the work that no longer fits stops, and the new work starts beside the rest. Each message gets its own answer, and several about the same thing share one.
- Type `@` and pick an agent to write to that agent alone. It gets your message in the middle of its work, usually within seconds, and answers in the chat. Its check, or a long command that it runs outside the sandbox, goes on meanwhile. An agent that hasn't started gets it when it starts, and one whose part the Reviewer is trying, once that is done. For one that has finished, or can't go on because the work is stopped or waits for you, the lead answers.
- On the right you see who is doing what now, and in the **Plan** tab how the project stands.
- An answer to one of your messages is highlighted and shows your message above it. Click that to go there.
- While you are scrolled up, a button takes you back to the latest messages. It says how many have arrived since.
- "Waiting for the Lead" under your message means that nobody has answered it yet. No message is lost when the app stops.
- Agents tell you when they start something and why, when there is something to see, when something goes wrong and when they are done. They write to each other to make their parts fit together, but only the lead gives out work. What you have approved, they change only after asking you. Exact names and formats they exchange are under **Details**. Passwords and keys are hidden.
- Typed smileys such as `:D`, `;)` or `<3` show as emojis.
- React to any message with an emoji. The three you use most are one click away, and the order is updated when you open or reload the page. The agent that wrote the message and the lead get your reaction right away when they are working, together with what you wrote about that message, and the others see it the next time they read the chat. A reaction counts like words but gets no answer: for that, write. The lead and the workers react too, to your messages and to each other's, when an emoji says it all: a 👍 from Worker 1 means that it has read your message and does what you ask. The number beside the emoji says how many reacted; hover over it to see who.
- When there is something to see, they show it: a picture, a video or a sound stands right in the message, several pictures and videos share a small grid where a click opens one in full, and any other file can be opened there. After a fix you see before and after.

### Commands

Type `/` in the message box. Without the slash, a word such as "stop" is an ordinary message to the lead.

- `/stop` stops everyone at once: their files stay, but a test that was running starts over later. `/pause` lets everyone finish what they are at, which can take a while, and starts nothing new. `/resume` continues after either. The header buttons do the same, and the pressed one shows when the app is still at it. The chat shows the app's answer to them, not the press itself. You can also tell the lead in the chat to go on.
- `/status` gets a short status reply from the lead, or from the worker you tag while it is working.
- `/how`, `/why` and `/teach` get the lead to explain, from the project's own history, how something works, why it was done that way, or the idea behind it. They change nothing.
- `/correct` asks the lead to prevent a recurring project mistake with a checked fix.
- `/eta` asks the lead how long the milestone still takes. It counts in the time agents need, with all that work side by side, and goes by how long they really took for earlier milestones in all your projects. The lead also says it on the start card, when a milestone begins and when a new plan changes it.
- `/approved` gets you the latest pictures and videos you approved as one download, ready to [pass on](#pictures-and-videos-to-pass-on). Add words to narrow it, such as `/approved only the videos`.
- `/model` opens the project settings. `/open` opens the delivered app.
- Any active skill can be sent as `/skill-name` plus your text. Tag an agent to send it to that agent. Otherwise it goes to the lead. In the Shop it goes with your request. The menu lists the skills meant to be typed, such as `/ketchup`, `/sharpen` and `/tdd`.

### How much agents talk

**Settings** > **General** > **Agent chatter**:

- **Tell me what they do** (default): agents write as described above. When a project's workers and its lead have written nothing for 10 minutes, the app asks one of them how far it is, and it tells you in a sentence. If the app can't even reach it for another 10 minutes, it says so in the chat, because that agent may be stuck.
- **Only what matters**: agents write to you only when something goes wrong, when the plan changes and when they answer you. They still write to each other when their work needs it.

### Messages

You can attach up to 10 files of up to 50 MB each (paste them, use **+**, or drop them anywhere in the window), which the message box shows before you send them and the agents can open, reply to a message with or without a ping, edit or delete your own messages, react, pin, mark as unread and copy a link to a message. Desktop notifications for mentions and deliveries appear while the tab is in the background. Turn them off in **Settings** > **General**.

### Pictures and videos to pass on

Send `/approved`, or ask the lead in your own words. The command is answered beside the running work, also while the project is paused. The lead looks through everything the agents sent, takes the newest version you said yes to of each, by an answer on its card, an emoji or in words, and sends them as one message. **Download all as zip** gives you one archive with a clear name for each file, ready to send to others. Of a large collection the chat shows the first few; the last, blurred one says how many more there are and opens them all, one by one. The message also says what is missing because you haven't approved it yet.

## Checks and proof

Every part has one check command. The worker runs exactly that check after its last edit, and its passing run is the proof. Nothing runs it again unless your branch moved meanwhile. The lead then reviews the commits. Every milestone gets a lead review.

A check runs in the worker's own copy on exactly what the worker submitted, which Slop Machine commits there first. Whatever the check changes is undone afterwards, except in folders Git ignores, so build caches carry over to the next run. For a milestone with several parts, the lead can add an integration part that depends on all the others. It starts once they are combined, so its check runs on the combined code, and it needn't change a file. Without such a part, the delivery says "merged check skipped". Check cards show the command, its exit code and the end of its output.

Checks have network access. They run with a private home folder unless **Use my home folder** is on. Each run gets its own temporary folder, removed when it ends. Workers install the packages the project needs themselves, inside their copy. They and the checks share the project's package caches (Go, npm and pip), so nothing is downloaded twice. The project's caches go when its last copy does. In Codex's sandbox a check can read your computer except your home folder, apart from the toolchains your `PATH` runs from there, and writes only to its copy and its own folders. On Windows it runs within the limits of [commands outside the sandbox](#commands-outside-the-sandbox) instead, so there it can read your home folder.

The worker runs its own check and fixes what fails within its turn, as you would by hand. When a part still fails its check, stalls or needs an answer, the lead decides at once how it goes on, and asks you if only you can say. The other parts run on meanwhile. When three fail in a row and nothing gets finished in between, the project pauses, and the chat says why. It also pauses when the finished parts still don't work together after two repairs. Choose **Resume** when you're ready: the count starts again.

## Your uncommitted files

Agents work from commits only. Before each milestone the lead looks at the files you haven't committed:

- Real work the milestone needs is committed for you, with your own Git, so your hooks run.
- Leftovers from your editor or tools are left alone.
- When the lead isn't sure, the chat asks once and lists the files, each with what changed (changed, new, deleted and so on): **Commit them**, **Put them aside** (Git's stash), **Throw them away** (names any new files it would delete: "This can't be undone.") or **Leave them**. The app runs exactly that Git command. It throws nothing away when a file changed after it asked, and looks again. **Leave them** waits until those files change.
- If a merge or rebase is unfinished in your folder, finish or cancel it first. The chat says so.

## Delivery

When a milestone passes its checks and the lead's review, Slop Machine brings it into the branch you have checked out with a plain Git fast-forward:

- Uncommitted files stay as long as Git doesn't have to overwrite them.
- If Git refuses because of your uncommitted files, the lead judges exactly those files, as above. It commits real work and re-applies the milestone on top. It stashes leftovers and brings them back right after. When it isn't sure, it asks the same question. If your stashed files clash with the milestone, Git keeps them in its stash and the chat names the stash.
- Any other refusal from Git goes to the lead as failed work, with Git's message. There is no "try again" card.
- If your branch moved meanwhile, Slop Machine puts the milestone on its newest commit right before the delivery and runs the check once more. In a project with several folders, a folder the milestone didn't change is checked as you have it now. If the work no longer fits, it goes to the lead like any failed work, and the milestone starts over on your new branch.
- With several folders, each folder gets its own commit. Git first tries the delivery in every folder, and only then do the folders change. If one still can't take its commit after others have, the project pauses with Git's message and **Resume** finishes the rest.

The delivery card shows the commit, how to run the result and what to try.

Submodules:

- Initialize each submodule at the commit the main repository records.
- Agents can read a submodule on a detached HEAD. To let them change it, check out a branch in it.
- Nested submodules are not supported.
- A delivery commits each changed submodule on its branch first, then the main repository with the new submodule versions.

Git LFS:

- Before a delivery writes anything, Slop Machine runs `git lfs fsck` to check that every large file is on your computer. If one is missing, the lead gets Git LFS's message as failed work.
- Git LFS's own pre-push hook uploads large files when finished work is pushed.
- Agents can't change `.lfsconfig`. A worker's change to it isn't committed.

Disk space: each worker gets its own copy, a `git worktree` of your repository with no branch checked out, so you can switch to any of your branches meanwhile. `git worktree list` shows the copies while they are in use. Only Slop Machine runs Git: agents never run `git` or `gh`, and their commands can read your repository's Git data but not change it, so they can't move your branches, tags or stash. The folders of a project with several folders lie side by side in the copy, as on your disk, so relative paths between them work. A worker gets only the submodules its part needs. Git LFS files come from your repository's own large-file store, never downloaded again, and the checked-out ones are copy-on-write clones of it where the disk supports it (`git lfs dedup`), so a copy's large files take almost no extra space. Copied ignored folders use copy-on-write where the disk supports it, as APFS does. Otherwise the chat says once how much space each worker's copy of that folder uses.

## Packed games, installers and other files

What you get as a file and not as source, such as a packed game, an installer or a film, comes whole into the folder `Finished` in your project folder, as soon as its task is finished. Each task gets a folder of its own there, named by the time and the task. The message in the chat has a button that opens it.

Git ignores `Finished`, so nothing in it is committed or uploaded. Slop Machine never changes what is in it: delete what you don't need any more. It goes only with the whole folder, when you remove a project that Slop Machine created.

## Branches, pushing and pull requests

Pushing is off by default. Turn on **Settings** > **General** > **Upload finished work** for every project, or set a project to **Default**, **Allowed** or **Not allowed** in its settings.

When pushing is allowed and your checked-out branch follows a branch on a remote (its upstream, such as `main` on GitHub), your upstream gets each task as soon as it is finished, and your project folder gets the whole milestone:

- **A task is finished.** It has passed its check and the Reviewer has tried it. Slop Machine pushes it to its own branch, `slop-machine/milestone-1-1a2b3c`, and on GitHub opens a pull request and merges it at once. Tasks that finish meanwhile go into the next pull request together. So your upstream can hold half of a milestone.
- **A milestone is finished.** The lead has reviewed all of it together. The same commits then go into your project folder, joined with commits you made there yourself.
- **In between.** When finished tasks aren't in your folder yet, **Now** in the project's sidebar says how many, and **Update my folder** brings them in. Files that you changed and didn't save in Git are listed first and put aside for the update only when you say so. They come back after it. When a program has the project open, such as an editor, it is named first too, so that you can save your work there. A finished milestone doesn't wait for that: its message names the program and says what to do when it asks about changed files. Slop Machine only sees programs that keep a file of the project open, as most big editors do, and none on Windows.
- **Others change the upstream.** Their commits join the agents' work, and an agent brings conflicts together. The lead is told and looks at what it means for the plan.

The lead knows what is merged and what your folder has, also when you merge or pull yourself, because Slop Machine asks Git each time. Every merge, failed merge and update of your folder is in the project's chat. When something fails, the chat says why once, and Slop Machine tries again every ten minutes.

- Pushing uses plain `git push` and your own Git setup. Slop Machine pushes only its own branches, only forward, and never overwrites or deletes a branch. The first milestone starts from the remote version of your branch, so your unpushed local commits stay out unless you chose **Commit them**. When you allow pushing later, after a milestone was delivered on your computer only, what that work was built on goes online with it, your own commits included.
- Every folder of the project, and every changed submodule, needs a branch with an upstream. A submodule goes before the project that uses it.
- With GitLab, Bitbucket or another host, finished tasks arrive on Slop Machine's branch and you merge it there.
- On GitHub, Slop Machine waits for the checks. When one fails, or GitHub refuses the merge, the lead gets the reviews, comments and check results and plans a fix.
- GitHub needs the [Slop Machine MCP GitHub App](https://github.com/apps/slop-machine-mcp). Install it for the repository with **Choose repos** and sign in under **Settings** > **MCP servers**. It needs read and write access to **Contents** and **Pull requests**, and read access to **Checks** and **Commit statuses**. Slop Machine runs `gh` with that sign-in's token, so your own `gh` login isn't used or changed.

With pushing off, or no upstream, every milestone is delivered into your project folder only.

## Opening the app

When a milestone is delivered, the lead says how to open the result: a file to open, or a command that starts the app and the local address it serves. **Open project** or **Run project** in the project header (or `/open`) opens the file, or runs the command in the project folder with your environment plus `HOST` and `PORT`. The header button and **Open the app** on the delivery card show the exact command first, such as "Runs: npm start"; when the header has no room for all of it, hover to read the rest. The app opens the address once it answers, waiting up to two minutes. **Stop app** stops it. A program with a window of its own, such as a game, just opens; close its window when you're done. Only the newest delivery card offers **Open the app**.

## Removing a project

**Remove project** is in the project settings. The confirm box and the chat say exactly what happens:

- A project Slop Machine created: its folder is deleted.
- A project you added: the folder's current state, including your later commits and unsaved edits, is saved on a local branch named `slop-machine/before-remove-…`. Then the folder goes back to the branch and commit it had when you added it, and Slop Machine's local branches are deleted. Files you hadn't committed stay in the folder as they are. Only where the project's commits changed the same lines a file goes back too, and the Shop names it: your version is on the saved branch. Submodules go back the same way, with only what they have locally; Remove never fetches or clones.
- Ignored files, such as Unity's `Library` folder, and anything already pushed stay.
- Slop Machine's own copies of the project are cleaned up. Unsaved work in them is saved on archive refs first.

The project disappears once its work has stopped and its folders are back. The Shop then says what was done. Remove changes nothing and says why in the project's chat when another project is inside the folder. Stop a running app first. Slop Machine deletes one of its branches only if it is still exactly where Slop Machine left it.

When Git can't put a folder back, for example because a merge or rebase is in progress or an ignored file sits where a restored file must go, the project stays in Slop Machine and its chat gives Git's own message, naming what to move. Your work is already saved on the backup branch. Press Remove again once that is fixed: it picks up where it stopped, also after Slop Machine was stopped halfway, and reuses the backup branch.

## Access cards and project settings

Project settings (**Settings** in the project header) hold:

- **Cost profile**: follow Settings, or choose one for this project.
- **Folders**: add or remove the project's repositories.
- **MCP servers**: switch each server on for the lead, the workers, or both.
- **Use my home folder**: commands and checks run with your real home folder, so tools find their licences and sign-ins. They can't change it. The project's code can then read your other sign-ins too.
- **Run outside the sandbox**: agents' commands and checks run outside the sandbox, for tools such as Unity that need system services. They can then read any file your account can, but still write only in their own folders. See [Commands outside the sandbox](#commands-outside-the-sandbox).
- **Upload finished work**: Default, Allowed or Not allowed.
- **Remove project**.

All switches are off by default and apply only to that project. A change applies to new turns.

When work needs a setting that is off, the chat shows one card, such as "This project needs Unity on your computer. Allow it?", with **Allow** and **Deny**. It says what allowing means for you. Only a button answers it. **Allow** turns the setting on at once, and the settings switch shows it too. Flipping the switch yourself also settles the card. Only the parts that need it wait; the rest keep running. With **Deny**, the lead plans without it. A **Deny** on uploading during a delivery delivers on your computer only.

The same kind of card asks before an agent uses one of your own skills: "An agent wants to use your own skill X. Allow it?", with **Allow** and **Deny**. **Allow** copies the skill into Slop Machine. After **Deny**, the work goes on without it.

## Missing programs

When a project needs a program that isn't on your computer, or only an old one, Slop Machine installs it. The start card lists such programs, and **Start** allows them. When a later milestone needs another, a card asks with **Allow** and **Deny**. After **Deny** the work goes on without it, and the lead says what is missing.

The programs go in a folder of the app's own, without a password, and nothing else on your computer changes. Only agents and the app use them, and they come before a program of yours with the same name. The app uses [mise](https://mise.jdx.dev) for this, a free tool that knows about a thousand programs, and downloads it (about 80 MB) when a project first needs one. PHP comes without its MySQL and GD extensions.

What can't be installed this way, such as a program with a licence, the lead explains step by step in the chat.

## Commands outside the sandbox

With **Run outside the sandbox** on, checks and agents' commands run outside the CLIs' sandbox, so tools that need system services, such as Unity, work. Your operating system still limits where they write. A command, and everything it starts, can create, change, move or delete files only in:

- its own copy of the project;
- its own temporary folder and private home folder;
- the project's package caches;
- on macOS and Linux, your account's cache folder (`~/Library/Caches`, `~/.cache`), where programs keep what they can make or download again. Some, such as test browsers, are run from there;
- on macOS and Linux, the computer's shared `/tmp`. What was already there can be overwritten but not removed or moved. On Linux a command can't remove its own files there either, so a tool that uses a fixed name in `/tmp`, as Unity does, can hang on its second run in the same copy;
- on macOS, two things in your account's own temporary folder: `TemporaryItems`, where apps keep a file while they save it, and the files and folders `mktemp` makes;
- on Linux, the shared memory in `/dev/shm`.

Every other write is refused. That includes the rest of your home folder, also with **Use my home folder** on: tools can read their licences and sign-ins there, but can't save anything. When a command ends, everything it started ends too, except on macOS and Linux a program that detaches itself on purpose, as a background service does. That one keeps the same limits. If your computer can't enforce this, the command doesn't start. Linux needs version 6.2 or newer with Landlock on.

This limits writing only:

- Commands can read every file you can, and use the network.
- Agents are told never to run Git. A command can't commit or change your repository, and its `git push` to a server fails.
- A command can ask a program that is already running, such as Docker or systemd, to do something for it.
- Slop Machine runs Git in a copy without this limit. Git settings a command left there don't count, but a Git filter of yours that runs a script from the project runs the copy's version of it.
- On Linux, a command can still change the permissions, owner and dates of your files.
- On Linux and Windows, two Unity projects that compile at the same time share one compiler. While a worker runs Unity, another worker's Unity or your own can fail with "access denied". Run it again when the first has finished.
- On Windows, the limits don't cover the commands Codex agents run in Codex's own sandbox. In our test that sandbox let a command delete a file outside the copy.
- On Windows, a command can also write in `AppData\LocalLow`, in the `AppDataLow` part of the registry and on FAT and exFAT drives. Unix tools that come with Git, such as `grep` and `sed`, can't start while a Git Bash window is open.

**Run project** has no such limit: it runs in your own folder, as if you typed the command. The button shows the command first.

For Unity, turn on **Run outside the sandbox** and **Use my home folder**. The editor then finds the licence that Unity Hub keeps there. Hub doesn't have to be open while agents work. Open it now and then, because it renews the licence.

## MCP servers

Paste a standard `mcpServers` JSON object in **Settings** > **MCP servers**. Each server needs its own name of 1–64 letters, digits, dashes or underscores.

- A command-line server has `command`, `args` and `env`. Put its secrets in `env`. `command` and `args` can use `$HOME`, `$PATH`, `$TMPDIR`, `$LANG` and `$LC_ALL` (also as `${HOME}`), which the server receives anyway. Any other variable, or an unset one, stops the server from starting, so no secret shows in the process list. `env` values are used exactly as written.
- A web server has an `http` or `https` `url` and optional `headers`. Put its secrets in `headers`.
- When you edit a server, a secret you leave out keeps its value. Changing its command, arguments or URL needs every secret again and switches the server off in every project.
- For a web server without headers, **Check sign-in** finds out how it signs in. When it uses OAuth, **Sign in** appears. This needs a server that supports discovery and client registration.
- GitHub's server (`https://api.githubcopilot.com/mcp/`) signs in through the Slop Machine MCP GitHub App: press **Sign in** and enter the code on GitHub. **Choose repos** installs the app on your account or organization. Agents' GitHub tools are read-only.
- When a sign-in runs out, the Shop shows "MCP sign-in required".

A new server is off in every project. Switching it on for the lead or the workers approves all its tools for that role. A command-line server runs with your normal permissions and can write outside the project. A web server's tools can change data in that service. The project's chat then tells the lead, which gives you a new start card or changes the plan when the server matters for the work. When your request names a tool or service the lead can't use yet, the lead looks on the web for how agents can use it. A card in the chat then tells you step by step what to set up, or you go on without it. For an MCP server you don't have to report back: the card ticks its steps off when the server is switched on in the project, and the lead hears it. The lead also hears it when a server can't be used any more, because you switched it off or removed it, or its sign-in ran out, and asks again if the work needs it.

A server that doesn't answer within 15 seconds when an agent starts is left out for that agent, which works on with its other tools.

Slop Machine is the only MCP server agents talk to. It calls your servers for them and keeps the secrets and sign-ins itself, in your system's credential store (the macOS Keychain, the Linux Secret Service or the Windows Credential Manager). A tool whose description or answer contains a stored secret is withheld. Where no credential store is available, the app refuses to save secrets. When it can't read the store, the servers show as locked. macOS may ask for Keychain access; choose **Always Allow**.

### A browser for the agents

With Playwright's server, the workers and the Tester can open a project's pages in a browser, click and look at them. It needs Node.js 20 or newer and Chrome. Paste this in **Settings** > **MCP servers**, and switch the server on for the workers in the project's settings:

```json
{
  "mcpServers": {
    "playwright": {
      "command": "npx",
      "args": ["-y", "@playwright/mcp@0.0.88", "--headless", "--isolated"]
    }
  }
}
```

A project you have just imported has no server on yet, so its Tester works without a browser and says that it couldn't look at the pages.

## Skills

Skills are short instructions agents follow when a part needs them. The library starts with the pstack skills and the house skills. Open it from **Settings** > **Skills**, and click a skill to read its files.

- **Upload** a skill as a zip, a folder or a single `SKILL.md`. A skill with the same name is replaced.
- **Scan this computer** finds skills in `~/.agents/skills`, `~/.codex/skills`, `~/.claude/skills` and plugin folders, and copies the ones you pick.
- **Archive** hides a skill from agents. **Restore** brings it back.

Agents learn, and what they learn is there for every project:

- **From you.** Give the lead a tip, such as how a program should be started. When it holds for other projects too, the lead keeps it as a skill at once, and the chat says so in a sentence. If you don't want it, say so in the chat.
- **From the work.** After each milestone the lead looks at what went wrong, what went well and what the workers found out. Most of the time there is nothing to keep, and it says nothing.
- **Clean-up.** The lead puts skills on the same subject together. A learned skill that no work has used for 30 days goes to the archive, where you can restore it. Built-in skills and your own are never archived by themselves. **Settings** > **Skills** shows how often agents were given each skill.
- **When you ask.** `/learn` with a link, an attached file or a folder's path makes a skill from it. `/learn what we just did` makes one from the project.

An agent that names an unknown skill goes on without it, and the chat notes it.

## Images

Ask for a picture in the Shop or a project chat, and it is made and posted in the chat. Pictures you attach serve as references. The agents choose how: a diagram, a chart or an icon is often best drawn with code, and a scene, a texture or a changed photo best generated. You can also say which you want.

Only Codex generates images. The lead and workers that run on Claude can ask it for one: they describe the picture, add references such as a design you approved, and look at the result before you see it. Without Codex signed in and allowed by the cost profile, agents draw with code, and image parts don't switch provider.

## Usage and provider switching

The Shop's right side shows each provider's usage windows with the percentage left. Hover for the reset time. Old or low readings are marked.

**Settings** > **Providers & limits**:

- Each provider's CLI, version and sign-in.
- **Reserve** per provider (default 5%). At or below it, no new workers start on that provider.
- **Switch workers on limit** (default on): a worker that hits a limit starts again on the other provider. When it's off, the project waits: "The AI allowance is used up for now. Work goes on by itself on Monday at 15:04." The lead goes on with another provider too, except when a limit stops it in the middle of a turn: then it waits. If your allowance is back earlier, for example because you changed your plan, the work goes on within a minute or two.

## Models and cost profiles

**Settings** > **Models & cost** holds three profiles: **Budget**, **Balanced** (default) and **All-in**. Each sets the allowed models, the most effort for parts, the lead model and its effort, and the small-edit model. A project follows the app's profile unless you choose another for it. Providers are treated as equals: the lead picks models by fit, with remaining usage as one input.

The models and their efforts are the ones your CLIs offer. The lead model **Automatic** never picks a small model, on any profile. A lead model you choose yourself is always used. You can't remove the chosen lead model from a profile's allowed models; switch the lead model first. To keep a project on one provider, give it a profile whose models all come from that provider.

## Updates, start on login, keep awake and storage

- **Settings** > **About** shows the version, commit and CLI versions. With **Check for updates** on (default), the app checks GitHub for a new release a minute after starting and then twice a day, and offers a **Download** button with the release notes. **Check now** checks at once. It never installs anything: open the new version yourself. The one that runs then quits, and the work goes on in the new one.
- **Start on login** (default on) adds the system's own login entry for the installed app: a launch agent on macOS, an autostart entry on Linux, a Run entry on Windows. The entry is renewed at each start and starts the app in the background, without opening the browser, with the `PATH` of its last start (on Windows, the one you have by then), so the provider CLIs are found. An app started with `--enable-agent-runs=false` also starts that way at login. A build or data folder in a temporary folder, such as a test run or a preview, is never registered.
- **Keep the computer awake while working** (default on) keeps the computer from idle sleep while agents work, using the system's own tool: `caffeinate` on macOS, `systemd-inhibit` on Linux, the power request on Windows. Closing the lid still sleeps.
- **Settings** > **App & storage** sets the port (default 47800, used from the next start; another free port is used when it's taken). It shows how much space app data uses and sets the free-space floor (automatic by default). When free space falls below the floor, new work waits and the Shop shows "Waiting for free disk space".

## Credentials

Slop Machine never handles your provider logins: Codex and Claude use their own CLI sign-ins. Git uses your own SSH agent and credential helpers. MCP secrets and sign-ins, including the GitHub sign-in, live in your system's credential store and are never given to agents.

## Safety

- The app listens only on your own computer, and only your browser session can use it.
- Agents work in their own copies, never in your folder. Only delivery writes there, with plain Git.
- Copies and temporary folders left by a crash are removed at the next start. A copy's unsaved work is saved first on an archive ref in your repository, where it outlives the copy. A copy whose repository Git can't reach, such as one on a drive that isn't plugged in, stays, and the log names it. Your own worktrees and branches are never touched.
- Your uncommitted work is committed, stashed or left alone. It is thrown away only when you press **Throw them away**.
- Every milestone is proved by the worker's own run of its check and reviewed by the lead before delivery.
- The app pushes only its own branches, only forward, and only when you allow it. No remote branch is overwritten or deleted.
- Files that look like passwords or keys (`.env`, `.envrc`, SSH private keys) and private key contents are never committed.
- Agents can't change `.lfsconfig`.
- Agents' GitHub tools are read-only.
- MCP secrets stay in the credential store. Anything that would show one to an agent is withheld.
- MCP servers, your home folder, running outside the sandbox and pushing stay off per project until you allow them.
- Commands outside the sandbox can write only in the copy and their own folders. Your operating system enforces it.
- Checks run in the worker's copy with a private home folder and their own temporary folder.
- Remove saves an added folder's state on a backup branch before resetting it.
