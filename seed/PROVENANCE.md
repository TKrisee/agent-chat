# Seed skill provenance

## pstack (third-party, redistributed under MIT)
- Source: https://github.com/backnotprop/pstack
- Commit: `b5041504c48fc9b357237d79e1fb6ebcbfe277ce` (2026-12-19)
- License: MIT, "Copyright (c) 2026 Lauren Tan". The full text is copied as `LICENSE` into each pstack skill folder below (sha256 `bc957ca6bee02792566a1a028d105e02e247c6e77cf057061674273da77b200e`), so the notice travels with every copy the app makes into its library.
- Taken: the eight skills that agent turns use, plus `unslop`, `principle-test-behavior-not-implementation`, `principle-attack-the-premise`, `tdd`, `bro`, `principle-experience-first`, and `ketchup`. The later seven were added on 2026-12-20 from the same commit. You can also send any library skill from the chat as a `/skill` command.
- Only each skill's `SKILL.md` is taken. Each one is copied byte for byte, without changes.
- Not taken: every other pstack skill, and each skill's `agents/openai.yaml`. That file is a generated Codex invocation policy, which the app doesn't need because it passes paths.
- Where the app's rules differ from a skill, the turn instructions in `prompts/` take precedence. For example, agents make no commits or pull requests. When a request is unclear, the Lead uses only the first step of `reframe`, with no citations and no web lookups. The skill files stay unedited.

| skill | file | sha256 |
|---|---|---|
| in-your-own-words | in-your-own-words/SKILL.md | `fa8ba74e27d7be371dc270ec78bbf816411477d0dfab185356c861ac8dd413ad` |
| sharpen | sharpen/SKILL.md | `aac4f8e6a1ffd70e3763314db37d3c2eb0cfea08bc63e98907aca6dae0343031` |
| reframe | reframe/SKILL.md | `1e2e8a11da838c9169dae6fb71257041cf4e91d58862d1629354648b9bd458f3` |
| principle-sequence-verifiable-units | principle-sequence-verifiable-units/SKILL.md | `ab0cc331cf317c07bb0ed6dd13ee9f618338b36e4e851521977bc5c4a8d429e1` |
| principle-never-block-on-the-human | principle-never-block-on-the-human/SKILL.md | `05030a7a083c337676f793881b4e93cd218e8f1dd676529f56e6ac1d3efb8d1f` |
| principle-prove-it-works | principle-prove-it-works/SKILL.md | `3d6c482e341974cfcb8d19ebf66fb1d4274d8673af35e36d3c231a6aa9e03f25` |
| principle-fix-root-causes | principle-fix-root-causes/SKILL.md | `79afd7e67d8951203231f6f1ccfc7b4a1f30d8d6cdb68e92755c80012414dbeb` |
| principle-subtract-before-you-add | principle-subtract-before-you-add/SKILL.md | `8c93bb9d1a7f38e2ef37655d93f0e790fa59903105af3d500cc8a663ebe45f3f` |
| unslop | unslop/SKILL.md | `2b823fd069e031c1420180be8e0d4f5e2fd25bf2c428049e5c835c59a489b5e0` |
| principle-test-behavior-not-implementation | principle-test-behavior-not-implementation/SKILL.md | `42afc1a2c7176363b6410cfde06a9fd3e96f5022ba86bdb8de4838ad65c2442d` |
| principle-attack-the-premise | principle-attack-the-premise/SKILL.md | `831e916c540f4b6b720b7472aeea6e6ef93996655e36cc2517221f6f2081b480` |
| tdd | tdd/SKILL.md | `eeb868e2dfebee528d730a67d7b17498fac4bb85dec2e38bc5c5176aca4d5d2f` |
| bro | bro/SKILL.md | `aa329d0ceeeecb6822a7174ad76bb07a7826a3c52ceb6a588dec4138815084bb` |
| principle-experience-first | principle-experience-first/SKILL.md | `58903529d733b1c1a7c9ccf127d45ef3c7d0d9f0b81164a4dc6b80efe6f2912b` |
| ketchup | ketchup/SKILL.md | `94d04bd4f4dd5d77229f2a349796b1863143edac7551a6c2068e1d80f73228b9` |

## Additional pstack skills

These 21 skills and one supporting file come from the same commit, byte for byte. Each folder includes the exact MIT license from the repository root. The generated `agents/openai.yaml` files are left out. The turn instructions in `prompts/` supply the offline and role-specific rules that take precedence.

| skill | file | sha256 |
|---|---|---|
| how | how/SKILL.md | `b911c4eac292e458e6685e445562c3aed98155b2be80b43d6d1ed1aa2b13c154` |
| why | why/SKILL.md | `6b65b3180f1f1bd3b696d7933daf900747410c82931d220a3f57a98addb1c0fd` |
| teach | teach/SKILL.md | `2c17f3c0a79536ca2fa3c20983def027ffd8abb4063d9bb3c97778b77557600d` |
| correct | correct/SKILL.md | `e347045d00c967a0b831ef883cc6ac79d21329aa10b5968637df95de7febf0ba` |
| blast-radius | blast-radius/SKILL.md | `4248d03e22365207d2e5f90c9542720f80a88a6b42fd542ef88dde3cf9f9223f` |
| technical-writing | technical-writing/SKILL.md | `0a620885599cdde5a0a31fa39878144c10f61c894b56bf4a9ff779496e718b14` |
| principle-foundational-thinking | principle-foundational-thinking/SKILL.md | `5c63eecf4b83ea5a99eda7a95a96cac0929d2dce7393d7089c83917bc12cf820` |
| principle-model-the-domain | principle-model-the-domain/SKILL.md | `97c6214dc6a18b93177dda6429185a8640878b36ddee6ec9400c23a0eb9be2d8` |
| principle-boundary-discipline | principle-boundary-discipline/SKILL.md | `c02c26cca3906bfd57829535f8fa7ee9e00df037b4dbb24e5f85ec9e12710b48` |
| principle-type-system-discipline | principle-type-system-discipline/SKILL.md | `9cd1ce345bc9d666c73c64c89c89164217b659aa4c4dde5600cbbe6f6e775461` |
| typescript-best-practices | typescript-best-practices/SKILL.md | `ec1dac086d3708e5940d45d250c30a37dd953b4e3cb2ca0692f5851d7a039e27` |
| typescript-best-practices | typescript-best-practices/references/patterns.md | `12e70c9419a8b3f5d6a1ab80e272c1f00a43ac0b3bbf72d68199033570e5de77` |
| principle-laziness-protocol | principle-laziness-protocol/SKILL.md | `1be6e7a435f26a75a76eb848b9c3d611b9977d0f5822361753244da25ca3ca45` |
| principle-redesign-from-first-principles | principle-redesign-from-first-principles/SKILL.md | `170e0a658783e43fee8ec5a8c2422a4abb8f69cef621dd1819a95910b8207034` |
| principle-migrate-callers-then-delete-legacy-apis | principle-migrate-callers-then-delete-legacy-apis/SKILL.md | `580ad9bb1a0994ecb924321ba49efc38a2f85c64e22c76fb133f57a78272a2e6` |
| principle-outcome-oriented-execution | principle-outcome-oriented-execution/SKILL.md | `10eb91633aa570355ba4bb37088fcade2b22e498df7a58edc749e65bc5a78e2d` |
| principle-make-operations-idempotent | principle-make-operations-idempotent/SKILL.md | `76ad0a99b6ff2a05a159accfeee48412d62f62774eb8d05bbff26a1f3aa3eab5` |
| principle-explain-the-number | principle-explain-the-number/SKILL.md | `e6a3f00991f4949cf18a0b5c77dd3126ca4402b8553f88c9c7905e577512676e` |
| benchmark-checklist | benchmark-checklist/SKILL.md | `5efd79495e3eebf3b53814861330fe812458212958f8f009492e866c329161f6` |
| architect | architect/SKILL.md | `aea83d7aa109eb73402182701b14c289844663ad9c8f959fedbef2df66787ce0` |
| principle-separate-before-serializing-shared-state | principle-separate-before-serializing-shared-state/SKILL.md | `2e5625d686b657e0b607c329fd8043bf50261b808239308fe4c6776e2817e95a` |
| principle-encode-lessons-in-structure | principle-encode-lessons-in-structure/SKILL.md | `228963799189f481827d6f28065f278bc2008ffa37030b1234cbd5814d36b9e9` |

## House skills (first-party, written for Slop Machine)
`milestones`, `check-commands`, `review`, `report`, `merge-conflicts`, `skill-writing`, `learn`, `status`, `eta`, `approved`, `web-pictures`, `web-videos`, `make-pictures`, and `inventory-first` were written for Slop Machine. They contain no third-party text.

## Redistribution check
- Everything here can be redistributed. Third-party skills are under MIT with the notice kept, and the rest is first-party.
- No file is flagged.
