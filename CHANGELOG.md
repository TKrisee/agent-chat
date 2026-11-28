# Changelog

## [0.26.0](https://github.com/TKrisee/agent-chat/compare/v0.25.0...v0.26.0) (2026-11-28)


### Features

* add advisory model preferences for project owners ([#82](https://github.com/TKrisee/agent-chat/issues/82)) ([09c533d](https://github.com/TKrisee/agent-chat/commit/09c533d23b7772f0d325192d57cb14219aeead3d))
* add chat file drops and managed app updates ([0ee088d](https://github.com/TKrisee/agent-chat/commit/0ee088dd94384cd2a3b57068927e0ef727eb2e72))
* add direct paths for chats and settings ([#88](https://github.com/TKrisee/agent-chat/issues/88)) ([e10239d](https://github.com/TKrisee/agent-chat/commit/e10239d39419dcf626d007c6afde51d20387755f))
* add model reasoning preferences and organize settings ([#86](https://github.com/TKrisee/agent-chat/issues/86)) ([f18bafa](https://github.com/TKrisee/agent-chat/commit/f18bafa65950057d99da5bca7303a32a69dde7c0))
* add one-shot workers and route operator group replies ([1d23ae5](https://github.com/TKrisee/agent-chat/commit/1d23ae5d3ff28ba4208218f6348389dee209950d))
* add unread navigation and attachment galleries ([c8e6868](https://github.com/TKrisee/agent-chat/commit/c8e68683c8e334605d2d9b6bdd369c25f3a7709e))
* advance PO work automatically after progress updates ([d1f1978](https://github.com/TKrisee/agent-chat/commit/d1f19789d09d90072bb0823437fb31975cab8512))
* complete the Go cutover and remove the Python app ([8d202c8](https://github.com/TKrisee/agent-chat/commit/8d202c8893b177f26c401c19f314046a2c220023))
* continue an existing assignment with its project owner ([c7158ac](https://github.com/TKrisee/agent-chat/commit/c7158ac07414ab8f0c421ac92d87645ac0fdef5f))
* give Root durable decisions and same-task hold resolution ([71dc9dc](https://github.com/TKrisee/agent-chat/commit/71dc9dcdf61387248b55d9ed5eb8f1ed67179cfd))
* highlight operator mentions and replies in project chat ([f0dad0e](https://github.com/TKrisee/agent-chat/commit/f0dad0ef00e93fe265f6e2efb64ed33251bd134d))
* install pinned Codex on first use ([3effc38](https://github.com/TKrisee/agent-chat/commit/3effc389bccd99d0477feca13d91496027bc9746))
* interrupt active project work and persist PO goals ([d7d556d](https://github.com/TKrisee/agent-chat/commit/d7d556d1c9844580db28db5e30e83c1abc0b9b7e))
* isolate worker workspaces and repair conflicting PO reviews ([2d1fcf2](https://github.com/TKrisee/agent-chat/commit/2d1fcf2f9d28b410c984a7ee63c923242487625d))
* let project owners build teams and deliver work across rounds ([8375fd8](https://github.com/TKrisee/agent-chat/commit/8375fd8ec4fd67549731510191ed87bf53b4bfbf))
* reload chat after committed app updates ([8355aaf](https://github.com/TKrisee/agent-chat/commit/8355aaf662e8af1367f7045e0fe6cd65b02aa35a))
* reuse project workspaces and clean accepted job scratch ([3ac465c](https://github.com/TKrisee/agent-chat/commit/3ac465c9da47f6746c4ae7b763d7f81f33bccde8))
* route PO progress and escalations through Root ([98d8177](https://github.com/TKrisee/agent-chat/commit/98d8177e0b85e20d6c966088744acd215752f551))
* run project controls from slash commands ([21b04fd](https://github.com/TKrisee/agent-chat/commit/21b04fdea38cc9eb77d123935de2c2c9e191830f))
* schedule dependent PO work items ([b1922f9](https://github.com/TKrisee/agent-chat/commit/b1922f924cacf9f32b2ed2fc3876404da0edb53d))
* scope the weekly quota guard to Codex jobs ([#92](https://github.com/TKrisee/agent-chat/issues/92)) ([2269612](https://github.com/TKrisee/agent-chat/commit/2269612575943762067dd91eeec03112c9b046a0))
* select the Codex CLI source in Settings ([e885dde](https://github.com/TKrisee/agent-chat/commit/e885dde874d14be42ee420b8b2c01bbe9eff4486))
* show agent models in the project sidebar ([3a0a060](https://github.com/TKrisee/agent-chat/commit/3a0a060047db6eb38ec3f7ce82da3714908d19be))
* show confirmed work and team coordination in project rooms ([b52c895](https://github.com/TKrisee/agent-chat/commit/b52c895e0e6a43729a1a320cb29d144c25ad8b86))
* show weekly allowance and guard new agent work ([e20858d](https://github.com/TKrisee/agent-chat/commit/e20858d6145d20b6308ea07022c9c3c429aa2ad1))
* simplify project activity and expose scope requests ([aedc419](https://github.com/TKrisee/agent-chat/commit/aedc4199598488601329dfa7097da6700c7a9cf3))
* support keyboard selection for mentions ([#90](https://github.com/TKrisee/agent-chat/issues/90)) ([1e82d81](https://github.com/TKrisee/agent-chat/commit/1e82d81c809a01fa49535566129ff907e7175702))
* support local model providers for project workers ([#84](https://github.com/TKrisee/agent-chat/issues/84)) ([41a2799](https://github.com/TKrisee/agent-chat/commit/41a279927dd62b31fd732f51cf99973e0875ad8c))


### Bug Fixes

* accept an explicit same-room recipient on agent group posts ([1671276](https://github.com/TKrisee/agent-chat/commit/16712762b6a042fcc7820e5d427a52b176c41978))
* add notes and highlight pending approvals ([4b8d48f](https://github.com/TKrisee/agent-chat/commit/4b8d48fd2622d3d297d6e9bbfaf011feea3d15e2))
* align attachment controls and clarify group activity ([43c3859](https://github.com/TKrisee/agent-chat/commit/43c3859b470bc351ed5cc1dc44bb40fd4f087f39))
* bound parent outcome summaries without losing reviews ([65101a8](https://github.com/TKrisee/agent-chat/commit/65101a8bfca54226fc5500af2250e05f6cbb1cd1))
* confirm original scope drafts after rejected reviews ([e7e0b21](https://github.com/TKrisee/agent-chat/commit/e7e0b217b8b36ad727354255dad6fdc411926677))
* confirm when project owner assignments start ([075311a](https://github.com/TKrisee/agent-chat/commit/075311aebe8164d3276f79c7b46f34ee5b17a327))
* constrain native actions to each agent job ([2935b63](https://github.com/TKrisee/agent-chat/commit/2935b634eea9a197c0438911f9af8635c1507c50))
* correct rejected child reviews before planning ([ae1ced3](https://github.com/TKrisee/agent-chat/commit/ae1ced3d4f75cc1ec83f89e2292f5907dcc9c46f))
* deliver approval decisions in Root chat ([d6aa544](https://github.com/TKrisee/agent-chat/commit/d6aa544be20d372450229becc7c9a3ec9f8870c4))
* deliver opted-in worker previews privately ([ad0a22d](https://github.com/TKrisee/agent-chat/commit/ad0a22db3b7aab4dc58878aed6986ac8de853c23))
* deliver worker summaries to the appointed project owner ([1c653e4](https://github.com/TKrisee/agent-chat/commit/1c653e4e241a63dae1ddb07f618d9a531522ba80))
* drain active jobs before applying updates ([22019c6](https://github.com/TKrisee/agent-chat/commit/22019c6a45cf222695ea7af1a7c8e0762d9782b9))
* enlarge and center the Settings cog ([e9e1a7b](https://github.com/TKrisee/agent-chat/commit/e9e1a7b0a874e6e8f99f1bedfcff188eccb88e34))
* fade successful chat command confirmations ([0971549](https://github.com/TKrisee/agent-chat/commit/09715492e8829c24c1711319e7a666841ce8d7ba))
* finish PO reports from accepted child results ([5b94c36](https://github.com/TKrisee/agent-chat/commit/5b94c36bd1854cf7cb45314d924c5862c8c5b685))
* give Root current project handoff status ([98f078e](https://github.com/TKrisee/agent-chat/commit/98f078e40da73ee80817f628f69cf28a095a8982))
* give Root the verified details behind blocked work ([f95598f](https://github.com/TKrisee/agent-chat/commit/f95598f2124290d29286f3ade018b9e5e889791c))
* guide agent work to completion and enable managed macOS installs ([5def65a](https://github.com/TKrisee/agent-chat/commit/5def65a33a42fa5a80eeeb60ee3b713928d65cce))
* highlight chat mentions and isolate sidebar coverage ([d3459d7](https://github.com/TKrisee/agent-chat/commit/d3459d7ffe4d45c920ee8f9cf105217735251f3a))
* include the legacy review conflict inspector ([16c75ea](https://github.com/TKrisee/agent-chat/commit/16c75ea27a09feded04dc54f121e9c93e54c7457))
* isolate chat rooms and enforce whitespace-free names ([2d2af68](https://github.com/TKrisee/agent-chat/commit/2d2af685c9881944f965a144cace19cc70d4c4d0))
* jump from reply quotes to original messages ([6d6cb05](https://github.com/TKrisee/agent-chat/commit/6d6cb0598fc8c67a897450ddc665e4f2d89125dd))
* jump to the latest read group message ([9b11894](https://github.com/TKrisee/agent-chat/commit/9b11894c940509465087afcb87784e8f7f7bddd9))
* keep child reviews moving and chat context responsive ([898b4f0](https://github.com/TKrisee/agent-chat/commit/898b4f0878bd0ee417328df2520be41f1b586828))
* keep technical blockers within the project team ([a8340cf](https://github.com/TKrisee/agent-chat/commit/a8340cfb3872afb6e162cf68173120e2b1900c24))
* keep the composer stable while messages send ([4dda1ee](https://github.com/TKrisee/agent-chat/commit/4dda1eef81702545c9fc5f546fd5dafbf5c0fd4e))
* keep the unread banner out of settings ([1eebb10](https://github.com/TKrisee/agent-chat/commit/1eebb101433160d92999bd52eb45fffa5751b83d))
* keep valid titled group posts from stranding PO plans ([f5db85d](https://github.com/TKrisee/agent-chat/commit/f5db85d60ac3c41cb9e5d34e1153bab521f6bc67))
* let operators recover held PO work after runner failures ([2c1b848](https://github.com/TKrisee/agent-chat/commit/2c1b848bfe3dd61348e44a7cdc037bad1f388f70))
* let POs self-correct mixed approval responses ([fc2a972](https://github.com/TKrisee/agent-chat/commit/fc2a97251558b2269c13356763fea5981c2303c6))
* let project stops proceed during message sends ([53e1062](https://github.com/TKrisee/agent-chat/commit/53e10626df36a10d2fb94ab0cd9e169611b0fc3c))
* limit receipt reuse to PO review decisions ([e4ef95d](https://github.com/TKrisee/agent-chat/commit/e4ef95d3cffcac644040065dd904884cec30e045))
* match and center the sidebar utility icons ([8e082c2](https://github.com/TKrisee/agent-chat/commit/8e082c260ce1338cb3b039d72992cf53ba427d32))
* match the rendered sidebar icon sizes ([dfb2edf](https://github.com/TKrisee/agent-chat/commit/dfb2edfc5382296d77ff701c1d5fa4ef5533bae0))
* move panel toggles into the chat topbar ([84ae369](https://github.com/TKrisee/agent-chat/commit/84ae369154990a35d2cbff225618c9c237c09552))
* move superseded work warnings into history ([01ace7e](https://github.com/TKrisee/agent-chat/commit/01ace7eb5b171b5945ab0a7dc00a6555b38b70c0))
* preserve chat scroll and align mobile layout ([d41ecb4](https://github.com/TKrisee/agent-chat/commit/d41ecb4e18ea6695ee29f64a7305427a0383a454))
* preserve existing reply context instructions ([84a8d83](https://github.com/TKrisee/agent-chat/commit/84a8d839d2b3cec258c9a3490d2aeb8690d691ae))
* preserve ordinary group history alongside work notices ([4e05d37](https://github.com/TKrisee/agent-chat/commit/4e05d37b1feb3cd3bfe3388fb20853c7e3cc8966))
* preserve recovered PO assignment lineage through worker dispatch ([1b2f5c4](https://github.com/TKrisee/agent-chat/commit/1b2f5c44f4770e89c67bbcc7d728b7a85a50bfe9))
* preserve unsupported worker action diagnostics ([db3a40a](https://github.com/TKrisee/agent-chat/commit/db3a40aaf59d06312500d02c0a159e735d2c2421))
* queue follow-on work without blocking busy workers or other lanes ([abbac02](https://github.com/TKrisee/agent-chat/commit/abbac0249ea97eba458374c3e6bd810824444e27))
* recover approval planning after rejected parent results ([8b442cd](https://github.com/TKrisee/agent-chat/commit/8b442cd5969586db085969d6dab75ff66375cdbd))
* recover child reviews rejected for an equivalent group recipient ([6598580](https://github.com/TKrisee/agent-chat/commit/6598580dbceaa9af13c2c236cd43712b96add331))
* recover independent PO reviews from existing worker receipts ([0ac6f66](https://github.com/TKrisee/agent-chat/commit/0ac6f66cc2a40d4573e58ba20905dcd169afa505))
* refresh the UI after switching Codex CLI sources ([6b3bbc3](https://github.com/TKrisee/agent-chat/commit/6b3bbc35950d3f6e7560a2a334fbf35ef68196e9))
* require task in the native structured action schema ([8de70a5](https://github.com/TKrisee/agent-chat/commit/8de70a56ee38e552f8d4e5a4d836322c0a8f9ae2))
* retain pinned attachments in PO reviews ([a52e19d](https://github.com/TKrisee/agent-chat/commit/a52e19d7922fa4866ac6f4c280998e68da61e30e))
* retain relevant execution context across turns ([899477e](https://github.com/TKrisee/agent-chat/commit/899477e4fbf817e311a66efa08feef62509cb978))
* reuse pinned worker attachments in PO reviews ([944b98d](https://github.com/TKrisee/agent-chat/commit/944b98d6332653f683f278fe1663e3f241bc38d6))
* rm doc ([7627439](https://github.com/TKrisee/agent-chat/commit/762743917623203368c9c5f72e0b833c1d89c089))
* safely repair rejected Root handoffs ([7a03b14](https://github.com/TKrisee/agent-chat/commit/7a03b1423ecbadcaca3643b9703b031b9e26785e))
* send chat with Enter and grow the composer automatically ([3c35a58](https://github.com/TKrisee/agent-chat/commit/3c35a58d3d6da019f74f36a2d533521c1d2fff2b))
* separate evidence handoffs from hold approvals ([bcf3cdc](https://github.com/TKrisee/agent-chat/commit/bcf3cdc23d1de1f25e9a8dda187a4587445a7cf1))
* separate parent planning from child result acceptance ([001e357](https://github.com/TKrisee/agent-chat/commit/001e35763b3dfa7045d8e9531e2cd9e3f946e4be))
* simplify settings navigation and move app updates ([34557b9](https://github.com/TKrisee/agent-chat/commit/34557b9c87b68bbff1830f9058467662bc248a68))
* stabilize agent workflows and present chat commands ([#80](https://github.com/TKrisee/agent-chat/issues/80)) ([c93e8aa](https://github.com/TKrisee/agent-chat/commit/c93e8aa5f8b8212e49f851d65b7408e297a37cea))
* streamline the chat composer and room header ([61de7cd](https://github.com/TKrisee/agent-chat/commit/61de7cd1f494519430929e8383a04523680728f1))
* supervise stalled work and attach visible delegation replies ([55063a7](https://github.com/TKrisee/agent-chat/commit/55063a7d5f49053c9c0ee2f522a36de7007be726))
* support larger attachment batches and image galleries ([88f82b3](https://github.com/TKrisee/agent-chat/commit/88f82b33b859fb5cf997a0a0e0362b32206526dd))
* tighten header controls and restore panel animations ([e048682](https://github.com/TKrisee/agent-chat/commit/e0486829b38575cb0f14d1eb6578a787794dde39))
* wait for scratch cleanup on service shutdown ([3fbb0de](https://github.com/TKrisee/agent-chat/commit/3fbb0de668fb36a5ece94ec2b35a3000b5f845d7))

## [0.25.0](https://github.com/TKrisee/agent-chat/compare/v0.24.0...v0.25.0) (2026-11-28)


### Features

* scope the weekly quota guard to Codex jobs ([#92](https://github.com/TKrisee/agent-chat/issues/92)) ([2269612](https://github.com/TKrisee/agent-chat/commit/2269612575943762067dd91eeec03112c9b046a0))

## [0.24.0](https://github.com/TKrisee/agent-chat/compare/v0.23.0...v0.24.0) (2026-11-28)


### Features

* support keyboard selection for mentions ([#90](https://github.com/TKrisee/agent-chat/issues/90)) ([1e82d81](https://github.com/TKrisee/agent-chat/commit/1e82d81c809a01fa49535566129ff907e7175702))

## [0.23.0](https://github.com/TKrisee/agent-chat/compare/v0.22.0...v0.23.0) (2026-11-28)


### Features

* add direct paths for chats and settings ([#88](https://github.com/TKrisee/agent-chat/issues/88)) ([e10239d](https://github.com/TKrisee/agent-chat/commit/e10239d39419dcf626d007c6afde51d20387755f))

## [0.22.0](https://github.com/TKrisee/agent-chat/compare/v0.21.0...v0.22.0) (2026-11-28)


### Features

* add model reasoning preferences and organize settings ([#86](https://github.com/TKrisee/agent-chat/issues/86)) ([f18bafa](https://github.com/TKrisee/agent-chat/commit/f18bafa65950057d99da5bca7303a32a69dde7c0))

## [0.21.0](https://github.com/TKrisee/agent-chat/compare/v0.20.0...v0.21.0) (2026-11-28)


### Features

* support local model providers for project workers ([#84](https://github.com/TKrisee/agent-chat/issues/84)) ([41a2799](https://github.com/TKrisee/agent-chat/commit/41a279927dd62b31fd732f51cf99973e0875ad8c))

## [0.20.0](https://github.com/TKrisee/agent-chat/compare/v0.19.7...v0.20.0) (2026-11-27)


### Features

* add advisory model preferences for project owners ([#82](https://github.com/TKrisee/agent-chat/issues/82)) ([09c533d](https://github.com/TKrisee/agent-chat/commit/09c533d23b7772f0d325192d57cb14219aeead3d))

## [0.19.7](https://github.com/TKrisee/agent-chat/compare/v0.19.6...v0.19.7) (2026-11-27)


### Bug Fixes

* stabilize agent workflows and present chat commands ([#80](https://github.com/TKrisee/agent-chat/issues/80)) ([c93e8aa](https://github.com/TKrisee/agent-chat/commit/c93e8aa5f8b8212e49f851d65b7408e297a37cea))

## [0.19.6](https://github.com/TKrisee/agent-chat/compare/v0.19.5...v0.19.6) (2026-11-27)


### Bug Fixes

* preserve existing reply context instructions ([84a8d83](https://github.com/TKrisee/agent-chat/commit/84a8d839d2b3cec258c9a3490d2aeb8690d691ae))
* supervise stalled work and attach visible delegation replies ([55063a7](https://github.com/TKrisee/agent-chat/commit/55063a7d5f49053c9c0ee2f522a36de7007be726))

## [0.19.5](https://github.com/TKrisee/agent-chat/compare/v0.19.4...v0.19.5) (2026-11-27)


### Bug Fixes

* deliver worker summaries to the appointed project owner ([1c653e4](https://github.com/TKrisee/agent-chat/commit/1c653e4e241a63dae1ddb07f618d9a531522ba80))
* preserve unsupported worker action diagnostics ([db3a40a](https://github.com/TKrisee/agent-chat/commit/db3a40aaf59d06312500d02c0a159e735d2c2421))

## [0.19.4](https://github.com/TKrisee/agent-chat/compare/v0.19.3...v0.19.4) (2026-11-27)


### Bug Fixes

* retain relevant execution context across turns ([899477e](https://github.com/TKrisee/agent-chat/commit/899477e4fbf817e311a66efa08feef62509cb978))

## [0.19.3](https://github.com/TKrisee/agent-chat/compare/v0.19.2...v0.19.3) (2026-11-27)


### Bug Fixes

* keep technical blockers within the project team ([a8340cf](https://github.com/TKrisee/agent-chat/commit/a8340cfb3872afb6e162cf68173120e2b1900c24))

## [0.19.2](https://github.com/TKrisee/agent-chat/compare/v0.19.1...v0.19.2) (2026-11-26)


### Bug Fixes

* drain active jobs before applying updates ([22019c6](https://github.com/TKrisee/agent-chat/commit/22019c6a45cf222695ea7af1a7c8e0762d9782b9))

## [0.19.1](https://github.com/TKrisee/agent-chat/compare/v0.19.0...v0.19.1) (2026-11-26)


### Bug Fixes

* limit receipt reuse to PO review decisions ([e4ef95d](https://github.com/TKrisee/agent-chat/commit/e4ef95d3cffcac644040065dd904884cec30e045))
* retain pinned attachments in PO reviews ([a52e19d](https://github.com/TKrisee/agent-chat/commit/a52e19d7922fa4866ac6f4c280998e68da61e30e))

## [0.19.0](https://github.com/TKrisee/agent-chat/compare/v0.18.15...v0.19.0) (2026-11-26)


### Features

* schedule dependent PO work items ([b1922f9](https://github.com/TKrisee/agent-chat/commit/b1922f924cacf9f32b2ed2fc3876404da0edb53d))

## [0.18.15](https://github.com/TKrisee/agent-chat/compare/v0.18.14...v0.18.15) (2026-11-26)


### Bug Fixes

* bound parent outcome summaries without losing reviews ([65101a8](https://github.com/TKrisee/agent-chat/commit/65101a8bfca54226fc5500af2250e05f6cbb1cd1))

## [0.18.14](https://github.com/TKrisee/agent-chat/compare/v0.18.13...v0.18.14) (2026-11-26)


### Bug Fixes

* separate evidence handoffs from hold approvals ([bcf3cdc](https://github.com/TKrisee/agent-chat/commit/bcf3cdc23d1de1f25e9a8dda187a4587445a7cf1))

## [0.18.13](https://github.com/TKrisee/agent-chat/compare/v0.18.12...v0.18.13) (2026-11-26)


### Bug Fixes

* jump from reply quotes to original messages ([6d6cb05](https://github.com/TKrisee/agent-chat/commit/6d6cb0598fc8c67a897450ddc665e4f2d89125dd))

## [0.18.12](https://github.com/TKrisee/agent-chat/compare/v0.18.11...v0.18.12) (2026-11-26)


### Bug Fixes

* keep the unread banner out of settings ([1eebb10](https://github.com/TKrisee/agent-chat/commit/1eebb101433160d92999bd52eb45fffa5751b83d))

## [0.18.11](https://github.com/TKrisee/agent-chat/compare/v0.18.10...v0.18.11) (2026-11-26)


### Bug Fixes

* highlight chat mentions and isolate sidebar coverage ([d3459d7](https://github.com/TKrisee/agent-chat/commit/d3459d7ffe4d45c920ee8f9cf105217735251f3a))
* preserve chat scroll and align mobile layout ([d41ecb4](https://github.com/TKrisee/agent-chat/commit/d41ecb4e18ea6695ee29f64a7305427a0383a454))
* support larger attachment batches and image galleries ([88f82b3](https://github.com/TKrisee/agent-chat/commit/88f82b33b859fb5cf997a0a0e0362b32206526dd))

## [0.18.10](https://github.com/TKrisee/agent-chat/compare/v0.18.9...v0.18.10) (2026-11-26)


### Bug Fixes

* reuse pinned worker attachments in PO reviews ([944b98d](https://github.com/TKrisee/agent-chat/commit/944b98d6332653f683f278fe1663e3f241bc38d6))

## [0.18.9](https://github.com/TKrisee/agent-chat/compare/v0.18.8...v0.18.9) (2026-11-26)


### Bug Fixes

* deliver opted-in worker previews privately ([ad0a22d](https://github.com/TKrisee/agent-chat/commit/ad0a22db3b7aab4dc58878aed6986ac8de853c23))

## [0.18.8](https://github.com/TKrisee/agent-chat/compare/v0.18.7...v0.18.8) (2026-11-26)


### Bug Fixes

* separate parent planning from child result acceptance ([001e357](https://github.com/TKrisee/agent-chat/commit/001e35763b3dfa7045d8e9531e2cd9e3f946e4be))

## [0.18.7](https://github.com/TKrisee/agent-chat/compare/v0.18.6...v0.18.7) (2026-11-26)


### Bug Fixes

* correct rejected child reviews before planning ([ae1ced3](https://github.com/TKrisee/agent-chat/commit/ae1ced3d4f75cc1ec83f89e2292f5907dcc9c46f))

## [0.18.6](https://github.com/TKrisee/agent-chat/compare/v0.18.5...v0.18.6) (2026-11-26)


### Bug Fixes

* recover approval planning after rejected parent results ([8b442cd](https://github.com/TKrisee/agent-chat/commit/8b442cd5969586db085969d6dab75ff66375cdbd))

## [0.18.5](https://github.com/TKrisee/agent-chat/compare/v0.18.4...v0.18.5) (2026-11-26)


### Bug Fixes

* add notes and highlight pending approvals ([4b8d48f](https://github.com/TKrisee/agent-chat/commit/4b8d48fd2622d3d297d6e9bbfaf011feea3d15e2))

## [0.18.4](https://github.com/TKrisee/agent-chat/compare/v0.18.3...v0.18.4) (2026-11-26)


### Bug Fixes

* deliver approval decisions in Root chat ([d6aa544](https://github.com/TKrisee/agent-chat/commit/d6aa544be20d372450229becc7c9a3ec9f8870c4))

## [0.18.3](https://github.com/TKrisee/agent-chat/compare/v0.18.2...v0.18.3) (2026-11-26)


### Bug Fixes

* recover independent PO reviews from existing worker receipts ([0ac6f66](https://github.com/TKrisee/agent-chat/commit/0ac6f66cc2a40d4573e58ba20905dcd169afa505))

## [0.18.2](https://github.com/TKrisee/agent-chat/compare/v0.18.1...v0.18.2) (2026-11-26)


### Bug Fixes

* give Root the verified details behind blocked work ([f95598f](https://github.com/TKrisee/agent-chat/commit/f95598f2124290d29286f3ade018b9e5e889791c))

## [0.18.1](https://github.com/TKrisee/agent-chat/compare/v0.18.0...v0.18.1) (2026-11-26)


### Bug Fixes

* jump to the latest read group message ([9b11894](https://github.com/TKrisee/agent-chat/commit/9b11894c940509465087afcb87784e8f7f7bddd9))

## [0.18.0](https://github.com/TKrisee/agent-chat/compare/v0.17.0...v0.18.0) (2026-11-26)


### Features

* add one-shot workers and route operator group replies ([1d23ae5](https://github.com/TKrisee/agent-chat/commit/1d23ae5d3ff28ba4208218f6348389dee209950d))

## [0.17.0](https://github.com/TKrisee/agent-chat/compare/v0.16.3...v0.17.0) (2026-11-26)


### Features

* show agent models in the project sidebar ([3a0a060](https://github.com/TKrisee/agent-chat/commit/3a0a060047db6eb38ec3f7ce82da3714908d19be))

## [0.16.3](https://github.com/TKrisee/agent-chat/compare/v0.16.2...v0.16.3) (2026-11-26)


### Bug Fixes

* let POs self-correct mixed approval responses ([fc2a972](https://github.com/TKrisee/agent-chat/commit/fc2a97251558b2269c13356763fea5981c2303c6))

## [0.16.2](https://github.com/TKrisee/agent-chat/compare/v0.16.1...v0.16.2) (2026-11-26)


### Bug Fixes

* move superseded work warnings into history ([01ace7e](https://github.com/TKrisee/agent-chat/commit/01ace7eb5b171b5945ab0a7dc00a6555b38b70c0))

## [0.16.1](https://github.com/TKrisee/agent-chat/compare/v0.16.0...v0.16.1) (2026-11-26)


### Bug Fixes

* finish PO reports from accepted child results ([5b94c36](https://github.com/TKrisee/agent-chat/commit/5b94c36bd1854cf7cb45314d924c5862c8c5b685))

## [0.16.0](https://github.com/TKrisee/agent-chat/compare/v0.15.2...v0.16.0) (2026-11-25)


### Features

* reuse project workspaces and clean accepted job scratch ([3ac465c](https://github.com/TKrisee/agent-chat/commit/3ac465c9da47f6746c4ae7b763d7f81f33bccde8))

## [0.15.2](https://github.com/TKrisee/agent-chat/compare/v0.15.1...v0.15.2) (2026-11-25)


### Bug Fixes

* confirm original scope drafts after rejected reviews ([e7e0b21](https://github.com/TKrisee/agent-chat/commit/e7e0b217b8b36ad727354255dad6fdc411926677))

## [0.15.1](https://github.com/TKrisee/agent-chat/compare/v0.15.0...v0.15.1) (2026-11-25)


### Bug Fixes

* constrain native actions to each agent job ([2935b63](https://github.com/TKrisee/agent-chat/commit/2935b634eea9a197c0438911f9af8635c1507c50))

## [0.15.0](https://github.com/TKrisee/agent-chat/compare/v0.14.5...v0.15.0) (2026-11-25)


### Features

* add unread navigation and attachment galleries ([c8e6868](https://github.com/TKrisee/agent-chat/commit/c8e68683c8e334605d2d9b6bdd369c25f3a7709e))
* route PO progress and escalations through Root ([98d8177](https://github.com/TKrisee/agent-chat/commit/98d8177e0b85e20d6c966088744acd215752f551))

## [0.14.5](https://github.com/TKrisee/agent-chat/compare/v0.14.4...v0.14.5) (2026-11-25)


### Bug Fixes

* accept an explicit same-room recipient on agent group posts ([1671276](https://github.com/TKrisee/agent-chat/commit/16712762b6a042fcc7820e5d427a52b176c41978))
* recover child reviews rejected for an equivalent group recipient ([6598580](https://github.com/TKrisee/agent-chat/commit/6598580dbceaa9af13c2c236cd43712b96add331))

## [0.14.4](https://github.com/TKrisee/agent-chat/compare/v0.14.3...v0.14.4) (2026-11-25)


### Bug Fixes

* keep child reviews moving and chat context responsive ([898b4f0](https://github.com/TKrisee/agent-chat/commit/898b4f0878bd0ee417328df2520be41f1b586828))

## [0.14.3](https://github.com/TKrisee/agent-chat/compare/v0.14.2...v0.14.3) (2026-11-25)


### Bug Fixes

* queue follow-on work without blocking busy workers or other lanes ([abbac02](https://github.com/TKrisee/agent-chat/commit/abbac0249ea97eba458374c3e6bd810824444e27))

## [0.14.2](https://github.com/TKrisee/agent-chat/compare/v0.14.1...v0.14.2) (2026-11-25)


### Bug Fixes

* preserve recovered PO assignment lineage through worker dispatch ([1b2f5c4](https://github.com/TKrisee/agent-chat/commit/1b2f5c44f4770e89c67bbcc7d728b7a85a50bfe9))

## [0.14.1](https://github.com/TKrisee/agent-chat/compare/v0.14.0...v0.14.1) (2026-11-25)


### Bug Fixes

* keep valid titled group posts from stranding PO plans ([f5db85d](https://github.com/TKrisee/agent-chat/commit/f5db85d60ac3c41cb9e5d34e1153bab521f6bc67))

## [0.14.0](https://github.com/TKrisee/agent-chat/compare/v0.13.2...v0.14.0) (2026-11-25)


### Features

* let project owners build teams and deliver work across rounds ([8375fd8](https://github.com/TKrisee/agent-chat/commit/8375fd8ec4fd67549731510191ed87bf53b4bfbf))

## [0.13.2](https://github.com/TKrisee/agent-chat/compare/v0.13.1...v0.13.2) (2026-11-25)


### Bug Fixes

* require task in the native structured action schema ([8de70a5](https://github.com/TKrisee/agent-chat/commit/8de70a56ee38e552f8d4e5a4d836322c0a8f9ae2))

## [0.13.1](https://github.com/TKrisee/agent-chat/compare/v0.13.0...v0.13.1) (2026-11-25)


### Bug Fixes

* let operators recover held PO work after runner failures ([2c1b848](https://github.com/TKrisee/agent-chat/commit/2c1b848bfe3dd61348e44a7cdc037bad1f388f70))

## [0.13.0](https://github.com/TKrisee/agent-chat/compare/v0.12.1...v0.13.0) (2026-11-25)


### Features

* give Root durable decisions and same-task hold resolution ([71dc9dc](https://github.com/TKrisee/agent-chat/commit/71dc9dcdf61387248b55d9ed5eb8f1ed67179cfd))
* highlight operator mentions and replies in project chat ([f0dad0e](https://github.com/TKrisee/agent-chat/commit/f0dad0ef00e93fe265f6e2efb64ed33251bd134d))

## [0.12.1](https://github.com/TKrisee/agent-chat/compare/v0.12.0...v0.12.1) (2026-11-25)


### Bug Fixes

* fade successful chat command confirmations ([0971549](https://github.com/TKrisee/agent-chat/commit/09715492e8829c24c1711319e7a666841ce8d7ba))

## [0.12.0](https://github.com/TKrisee/agent-chat/compare/v0.11.0...v0.12.0) (2026-11-25)


### Features

* isolate worker workspaces and repair conflicting PO reviews ([2d1fcf2](https://github.com/TKrisee/agent-chat/commit/2d1fcf2f9d28b410c984a7ee63c923242487625d))


### Bug Fixes

* include the legacy review conflict inspector ([16c75ea](https://github.com/TKrisee/agent-chat/commit/16c75ea27a09feded04dc54f121e9c93e54c7457))

## [0.11.0](https://github.com/TKrisee/agent-chat/compare/v0.10.0...v0.11.0) (2026-11-25)


### Features

* advance PO work automatically after progress updates ([d1f1978](https://github.com/TKrisee/agent-chat/commit/d1f19789d09d90072bb0823437fb31975cab8512))
* run project controls from slash commands ([21b04fd](https://github.com/TKrisee/agent-chat/commit/21b04fdea38cc9eb77d123935de2c2c9e191830f))

## [0.10.0](https://github.com/TKrisee/agent-chat/compare/v0.9.1...v0.10.0) (2026-11-25)


### Features

* continue an existing assignment with its project owner ([c7158ac](https://github.com/TKrisee/agent-chat/commit/c7158ac07414ab8f0c421ac92d87645ac0fdef5f))

## [0.9.1](https://github.com/TKrisee/agent-chat/compare/v0.9.0...v0.9.1) (2026-11-25)


### Bug Fixes

* refresh the UI after switching Codex CLI sources ([6b3bbc3](https://github.com/TKrisee/agent-chat/commit/6b3bbc35950d3f6e7560a2a334fbf35ef68196e9))

## [0.9.0](https://github.com/TKrisee/agent-chat/compare/v0.8.1...v0.9.0) (2026-11-25)


### Features

* select the Codex CLI source in Settings ([e885dde](https://github.com/TKrisee/agent-chat/commit/e885dde874d14be42ee420b8b2c01bbe9eff4486))

## [0.8.1](https://github.com/TKrisee/agent-chat/compare/v0.8.0...v0.8.1) (2026-11-25)


### Bug Fixes

* safely repair rejected Root handoffs ([7a03b14](https://github.com/TKrisee/agent-chat/commit/7a03b1423ecbadcaca3643b9703b031b9e26785e))

## [0.8.0](https://github.com/TKrisee/agent-chat/compare/v0.7.0...v0.8.0) (2026-11-25)


### Features

* install pinned Codex on first use ([3effc38](https://github.com/TKrisee/agent-chat/commit/3effc389bccd99d0477feca13d91496027bc9746))

## [0.7.0](https://github.com/TKrisee/agent-chat/compare/v0.6.2...v0.7.0) (2026-11-25)


### Features

* reload chat after committed app updates ([8355aaf](https://github.com/TKrisee/agent-chat/commit/8355aaf662e8af1367f7045e0fe6cd65b02aa35a))

## [0.6.2](https://github.com/TKrisee/agent-chat/compare/v0.6.1...v0.6.2) (2026-11-25)


### Bug Fixes

* give Root current project handoff status ([98f078e](https://github.com/TKrisee/agent-chat/commit/98f078e40da73ee80817f628f69cf28a095a8982))
* let project stops proceed during message sends ([53e1062](https://github.com/TKrisee/agent-chat/commit/53e10626df36a10d2fb94ab0cd9e169611b0fc3c))

## [0.6.1](https://github.com/TKrisee/agent-chat/compare/v0.6.0...v0.6.1) (2026-11-24)


### Bug Fixes

* confirm when project owner assignments start ([075311a](https://github.com/TKrisee/agent-chat/commit/075311aebe8164d3276f79c7b46f34ee5b17a327))

## [0.6.0](https://github.com/TKrisee/agent-chat/compare/v0.5.4...v0.6.0) (2026-11-24)


### Features

* simplify project activity and expose scope requests ([aedc419](https://github.com/TKrisee/agent-chat/commit/aedc4199598488601329dfa7097da6700c7a9cf3))

## [0.5.4](https://github.com/TKrisee/agent-chat/compare/v0.5.3...v0.5.4) (2026-11-24)


### Bug Fixes

* match the rendered sidebar icon sizes ([dfb2edf](https://github.com/TKrisee/agent-chat/commit/dfb2edfc5382296d77ff701c1d5fa4ef5533bae0))

## [0.5.3](https://github.com/TKrisee/agent-chat/compare/v0.5.2...v0.5.3) (2026-11-24)


### Bug Fixes

* match and center the sidebar utility icons ([8e082c2](https://github.com/TKrisee/agent-chat/commit/8e082c260ce1338cb3b039d72992cf53ba427d32))

## [0.5.2](https://github.com/TKrisee/agent-chat/compare/v0.5.1...v0.5.2) (2026-11-24)


### Bug Fixes

* enlarge and center the Settings cog ([e9e1a7b](https://github.com/TKrisee/agent-chat/commit/e9e1a7b0a874e6e8f99f1bedfcff188eccb88e34))

## [0.5.1](https://github.com/TKrisee/agent-chat/compare/v0.5.0...v0.5.1) (2026-11-24)


### Bug Fixes

* simplify settings navigation and move app updates ([34557b9](https://github.com/TKrisee/agent-chat/commit/34557b9c87b68bbff1830f9058467662bc248a68))

## [0.5.0](https://github.com/TKrisee/agent-chat/compare/v0.4.0...v0.5.0) (2026-11-24)


### Features

* interrupt active project work and persist PO goals ([d7d556d](https://github.com/TKrisee/agent-chat/commit/d7d556d1c9844580db28db5e30e83c1abc0b9b7e))

## [0.4.0](https://github.com/TKrisee/agent-chat/compare/v0.3.0...v0.4.0) (2026-11-24)


### Features

* show confirmed work and team coordination in project rooms ([b52c895](https://github.com/TKrisee/agent-chat/commit/b52c895e0e6a43729a1a320cb29d144c25ad8b86))


### Bug Fixes

* preserve ordinary group history alongside work notices ([4e05d37](https://github.com/TKrisee/agent-chat/commit/4e05d37b1feb3cd3bfe3388fb20853c7e3cc8966))

## [0.3.0](https://github.com/TKrisee/agent-chat/compare/v0.2.4...v0.3.0) (2026-11-24)


### Features

* show weekly allowance and guard new agent work ([e20858d](https://github.com/TKrisee/agent-chat/commit/e20858d6145d20b6308ea07022c9c3c429aa2ad1))

## [0.2.4](https://github.com/TKrisee/agent-chat/compare/v0.2.3...v0.2.4) (2026-11-24)


### Bug Fixes

* align attachment controls and clarify group activity ([43c3859](https://github.com/TKrisee/agent-chat/commit/43c3859b470bc351ed5cc1dc44bb40fd4f087f39))

## [0.2.3](https://github.com/TKrisee/agent-chat/compare/v0.2.2...v0.2.3) (2026-11-24)


### Bug Fixes

* keep the composer stable while messages send ([4dda1ee](https://github.com/TKrisee/agent-chat/commit/4dda1eef81702545c9fc5f546fd5dafbf5c0fd4e))
* tighten header controls and restore panel animations ([e048682](https://github.com/TKrisee/agent-chat/commit/e0486829b38575cb0f14d1eb6578a787794dde39))

## [0.2.2](https://github.com/TKrisee/agent-chat/compare/v0.2.1...v0.2.2) (2026-11-24)


### Bug Fixes

* isolate chat rooms and enforce whitespace-free names ([2d2af68](https://github.com/TKrisee/agent-chat/commit/2d2af685c9881944f965a144cace19cc70d4c4d0))
* move panel toggles into the chat topbar ([84ae369](https://github.com/TKrisee/agent-chat/commit/84ae369154990a35d2cbff225618c9c237c09552))
* send chat with Enter and grow the composer automatically ([3c35a58](https://github.com/TKrisee/agent-chat/commit/3c35a58d3d6da019f74f36a2d533521c1d2fff2b))

## [0.2.1](https://github.com/TKrisee/agent-chat/compare/v0.2.0...v0.2.1) (2026-11-24)


### Bug Fixes

* streamline the chat composer and room header ([61de7cd](https://github.com/TKrisee/agent-chat/commit/61de7cd1f494519430929e8383a04523680728f1))

## [0.2.0](https://github.com/TKrisee/agent-chat/compare/v0.1.0...v0.2.0) (2026-11-24)


### Features

* add chat file drops and managed app updates ([0ee088d](https://github.com/TKrisee/agent-chat/commit/0ee088dd94384cd2a3b57068927e0ef727eb2e72))
* complete the Go cutover and remove the Python app ([8d202c8](https://github.com/TKrisee/agent-chat/commit/8d202c8893b177f26c401c19f314046a2c220023))


### Bug Fixes

* guide agent work to completion and enable managed macOS installs ([5def65a](https://github.com/TKrisee/agent-chat/commit/5def65a33a42fa5a80eeeb60ee3b713928d65cce))
* rm doc ([7627439](https://github.com/TKrisee/agent-chat/commit/762743917623203368c9c5f72e0b833c1d89c089))
