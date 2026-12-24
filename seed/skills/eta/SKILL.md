---
name: eta
description: "Apply when you say how long work takes: on the start card, when a milestone begins, when a new plan changes it, and for /eta. Counted in agents' time, once the plan says how many agents work."
---

# ETA

Say when the customer has the milestone, counted in the time agents need, never in the time people would need. Agents write in minutes what takes a person a day. A slow build or test run takes them as long as anyone.

1. **Plan first.** Each part is one agent, and they work side by side. Before the parts are planned there is no estimate.
2. **Go by measured times.** `times.json`, beside the project's `context.json`, has the latest milestones of all the customer's projects, this one's first: what the project is (`about`), how many agents worked, the minutes in which at least one of them did, and the minutes of each part with its check and review. Find the milestones most like yours, in what they are built with and how big they are, and compare each part with the most similar ones. A part without minutes wasn't measured, so its milestone took longer than it says.
3. **Follow the longest chain, don't add up.** Parts side by side take as long as the slowest of them. Add a part that waits for others, another round when there are more parts than `workers_at_once`, and your own last look at the whole. Then see whether whole milestones with as many agents took about that long.
4. **Give a range and what it rests on**, in one sentence: "About 40 to 60 minutes: five agents work side by side, and the slowest part, the timetable, is like one that took half an hour." Name other projects only when that helps the customer. With nothing like it measured, say that it is a rough guess.
5. **While work runs**, take off what the running parts have had already. The minutes of a part you planned anew include those from before. When one takes longer than you said, say which and why, and give the new time. Don't stretch the old one quietly.

Say it once, and again only when it changes enough to matter to them. Time when the work is stopped or waits for the customer doesn't count, so say it when their answer holds things up.
