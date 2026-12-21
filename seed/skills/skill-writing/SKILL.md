---
name: skill-writing
description: "Apply when creating or editing a skill in the library. A short trigger-style description, and concrete do/don't lines drawn from real failures."
---

# Writing skills

- **A skill is a `SKILL.md` under ~40 lines:** frontmatter with `name` (the folder name, lowercase-hyphenated) and `description`, then the guidance.
- **The description is the trigger:** say when to apply it ("Apply when writing Vite checks…"), plus the one-line gist. The index shows only this line, so it decides whether the skill gets picked.
- **Write concrete lines from what actually happened:** the failed check, the fix that worked, the operator's correction. "In Vite projects, the check is `npm run build && npm test -- --run`; plain `npm test` waits in watch mode" beats "make sure tests run properly".
- **Edit rather than add.** If a skill already covers the area, change that one. Never restate what a skill already says.
- **No generic advice** ("write clean code", "test thoroughly"). If a line wouldn't have changed what an agent did, cut it.
- **Large material goes in `references/`** beside the `SKILL.md`, and the `SKILL.md` keeps a map ("queues → references/queues.md") so agents open only the file they need.
- Nothing to learn is a valid result. Don't write a skill to have written one.
