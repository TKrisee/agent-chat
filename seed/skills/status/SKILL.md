---
name: status
description: "Answer /status: where the project stands right now, in a few plain sentences the operator can act on."
---

# Status

The operator sent `/status`. Answer from the facts you have now: the plan, each part's state, the latest check results and any open question. Don't answer from memory of earlier turns. If you were tagged (`@Worker 2`), cover only your own part.

Say, in this order, and skip any line that has nothing to say:

1. **Where it stands.** The milestone and how far along it is, such as "Milestone 2 of 3, two of four parts done."
2. **What works now.** What the operator could try today.
3. **In progress.** Who is on what, in one line each, such as "Worker 2 is wiring the Clear purchased button."
4. **Stuck or waiting.** Anything blocked, and anything that needs the operator. Say exactly what they need to decide or provide.
5. **Next.** The next thing that will happen and, if you are the Lead, how long it still takes by [`eta`](../eta/SKILL.md).

Use the ketchup voice: short, plain sentences, no jargon. Leave out hashes, paths, commands and test counts. Never say something passed unless the app's check says so. Five lines at most, plus one line per open question.
