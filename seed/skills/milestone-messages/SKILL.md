---
name: milestone-messages
description: "Apply when writing anything the operator reads at a milestone: a plan, a milestone review or delivery summary. Lead with the verdict, then explain each item in plain words, as much as helps the operator understand the plan."
---

# Milestone messages

The operator is often not technical. They should know in ten seconds where things stand and what, if anything, needs them. After that, explaining is welcome: say enough that they understand what you plan and why, in plain words.

## Order
1. **Where it stands**, in 1–3 plain sentences: what works, the biggest problem, what happens next.
2. **What needs the operator**: a decision, a test only they can do, a missing file or login. Leave it out when nothing does; never write "nothing needed".
3. **The details**, item by item, each starting with its state so they can skim or read on.

## Plain, not padded
- Explain as much as helps the operator follow the plan: what you found, what you'll do about it, and why it comes in that order. Length is fine; filler isn't.
- Say what the operator would notice ("Suburbs can't be played yet"), not what the code is ("SuburbsRouteDefinition is unregistered").
- Name the state once, as a plain word at the start: **Works**, **Partly**, **Broken**, **Missing**, **Not checked**. Don't repeat "What exists / What is missing" headings for every item.
- No file paths, class names, issue numbers or tool names unless the operator used them first. Proper nouns the operator knows (map names, weapon names) are fine.
- Cut words that carry no news: "needs investigation and fixes", "remains", "is present", "were observed in the tested copy". Say what the problem is and what you'll do instead.

## Reviews and deliveries
- First line: did it work, and what can the operator try now.
- Then what didn't make it, why, and what happens to it next.
- Never claim a check passed unless the app's check result says so.

## Example

Not this:
> ### Weapons and combat
> **What exists**
> Eight weapons are registered, including six firearms and two melee weapons.
> **What is missing**
> The rocket projectile references a missing mesh. Weapons need playtesting, a larger roster and improved combat flow.

This:
> **Weapons**: Partly. All 8 weapons are in the game, but the rocket launcher's projectile has no 3D model, so it's invisible when fired. Nobody has played them against enemies yet. M2 fixes the rocket; M5 adds the extra guns and melee weapons you asked for and reworks combat flow to feel closer to Darktide.
