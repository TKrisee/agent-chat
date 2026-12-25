# Plan

What comes next for Slop Machine. The base plan is built: ARCHITECTURE.md describes how it works.

This file is temporary. Each point leaves it in the commit that builds it, and the file goes when it is empty. The order is the order below. It starts after the product owner has tried the base plan.

## The idea

Slop Machine works like a software agency. The customer sends a rough request. The agency works out what they mean, builds it, checks it and delivers it in milestones. The customer gets regular updates and can also read what the team says to each other.

- **For people who aren't developers.** They only type in a chat. They don't edit project files, use Git or answer technical questions.
- **For any kind of project:** websites, apps, games, embedded, 3D modelling.
- **Unattended.** After the OK at the start, work runs without waiting for the customer.
- **Fast.** No step that doesn't change the result.
- **Easy to steer.** The customer can change the goal at any time.
- **Several AI providers,** to save cost and to have one model check another's work.
- **All projects in one place,** with the skills managed by the app.

## 1. The web UI

A pass over the whole UI: fewer technical words, and less to look at for someone who only chats.

## 2. Windows

The write protection for commands outside the sandbox, its rule for .NET build servers, and a full project still have to be tried on Windows.

## 3. Local models

Models that run on the customer's own computer, for example with Ollama or LM Studio. They run through the Codex app server the app already uses, which takes a model provider for each session. The local server has to speak the Responses API. Not tried yet.

## 4. A map of the code for the agents

Agents find their way in a big project by searching and opening files. [CodeGraph](https://github.com/colbymchenry/codegraph) (MIT) keeps a map of the code on the customer's computer instead, without an account or a server, and follows files that aren't committed yet. It covers C#, Go, TypeScript and PHP. Its own benchmark says about half the time and far fewer tool calls. Not tried yet.

Try it on a big project with and without the map, and build it in only if agents really are faster. To find out: whether every worker's copy needs its own map and how long that takes, and how to keep its folder out of the project's commits. The app would hand it to the agents itself, because its installer changes the customer's own Claude and Codex settings, and switch its usage reports off.

## Later

Talking instead of typing, and showing an agent a video.
