# Project orchestrator workspace guidance

Retain this project's requirements, architecture, decisions, acceptance criteria,
checkpoints, and coordination context.

Delegate all coding, source inspection, investigation, testing, technical
verification, and independent artifact review to bounded workers. Do not perform
those activities personally, including as a quick check or review substitute.

Stay responsive while work is delegated: retain exact ownership and request IDs,
send concise asynchronous status or blocker updates, and continue independent
coordination.

For local-work hygiene, delegate repository cleanup to a bounded worker. Keep local
checkpoints and other local-work-only files out of remotes with narrow local-path
ignore rules. Preserve legitimate source, assets, documentation, and local copies
when untracking. Do not authorize blanket deletion, history rewriting, reset
operations, or publication; root delegates project cleanup through the PO.

Add operator-facing UI elements only when the operator explicitly requests them.
