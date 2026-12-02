# Goal 0010 refactor program closure evidence — 2026-12-01

## Authority and status

This record assembles evidence for the [refactor program](../goals/archive/0010-refactor-program.md#done-when).
It does not amend the goal, re-review any slice, or record the owner's verdict. No completion is
claimed. The goal remains active; Tier 3 requires independent review of this record and the
owner's recorded verdict before archival.

- Evidence checkout: `docs/0010-closure-record`.
- Original assembly: both `git rev-parse HEAD` and `origin/main` at branch creation were
  `fb5e004fccfd9cbc61c47825bb45b22ff935c20e`.
- Refresh: re-read `origin/main` at `b85dabb4633a857e0c905a7bdfc4110eaec01c81`; the evidence
  branch's `git rev-parse HEAD` before this refresh was `b261f7d6b4ea1e155fb1aa47a15f024b38a9c38b`.
- [#335](https://github.com/wxxb789/symmetry/pull/335) (`1fc6ce762a2e2cf2754596de10f31672dbcb8159`)
  corrected W6-13's wave disposition to match its #329 landing and post-landing binding.
  [#336](https://github.com/wxxb789/symmetry/pull/336) (`b85dabb4633a857e0c905a7bdfc4110eaec01c81`)
  added the two missing TODO carries and recorded counts for the unowned lint gates. This refresh
  follows those records without changing the historical contract evidence.
- Bind independent review to the published PR head, not either `main` snapshot.

## Per-slice mapping

The 113 rows below reproduce the six wave tables, including the three A-slices in Wave 5.
The disposition column records the goal's wave-table wording even where later evidence differs.
An em dash in the PR and commit columns means no PR was identified for that row, not a failed
acceptance or an unmerged PR. Every numbered PR below was found in the first-parent history of
`main`. The last column identifies unresolved work and exceptions; see the carry findings below.

The contract column identifies the **measured working file**, not necessarily its historical
binding revision. Do not equate current bytes with the bytes a worker used. The next section
separates revision-specific evidence from that inventory. `contracts/` and `findings/` references
are relative to the GDD state root.

### Wave 1 — low-risk enablers

| Slice | Disposition in the program | PR | Merge commit on `main` | Contract in GDD state | Measured SHA-256 | Carry or qualification |
| --- | --- | --- | --- | --- | --- | --- |
| W1-01 | merged | [#157](https://github.com/wxxb789/symmetry/pull/157) | `6a815c0fc72393f9ccc1cdde5a516a2f8176eb9c` | `contracts/goal-rf-w1-01-ci-quality-plane.md` | `709e2a9d3dbb5aadcff499a756407f2dbf30a6654eb6890a1bdcee56eb5b3c8b` | — |
| W1-02 | merged | [#138](https://github.com/wxxb789/symmetry/pull/138) | `6099f26f564f72d6b0629159f08fdcb3de972190` | `contracts/goal-rf-w1-02-control-dep-hygiene.md` | `8276029c6484f97ef34bc480fcbbfbf380421dccffa9a5157f3fc6acb802d6e6` | — |
| W1-03 | merged | [#147](https://github.com/wxxb789/symmetry/pull/147) | `27486cbc5410bfa311b1646d1d67fad9abefaba2` | `contracts/goal-rf-w1-03-web-credo-strict.md` | `f0a07b35b6b3ed7ff9d3582f2fe32d16f4b9643802f180e5ca848397b783da29` | — |
| W1-04 | merged | [#143](https://github.com/wxxb789/symmetry/pull/143) | `4dd374bdcdbe09a05287e77ad90faaa949fcddcd` | `contracts/goal-rf-w1-04-platform-split.md` | `1ee84d31f46027b15ea19029df6100f4b9062f13b9ed9c4ed1cc0babcfc00c85` | — |
| W1-05 | merged | [#144](https://github.com/wxxb789/symmetry/pull/144) | `6117e1983860c8fe1862747a6513bdf33be126a6` | `contracts/goal-rf-w1-05-app-go-split.md` | `fad49a75000de71e9fdb1afaf43b3f3760cc6d9db3e5c28e30f65d1f79c90ca5` | — |
| W1-06 | merged | [#142](https://github.com/wxxb789/symmetry/pull/142) | `c8f20186cb71e6071c773bba1654f4f47a6fda7b` | `contracts/goal-rf-w1-06-daemon-deadcode.md` | `a176fe278d14fe5229f558764ea73d37f845b34598ca485f1685f8eabf84c91a` | — |
| W1-07 | merged | [#141](https://github.com/wxxb789/symmetry/pull/141) | `68176932561e54bbe5d8d5e3ee331a27021b6eb5` | `contracts/goal-rf-w1-07-app-state-hygiene.md` | `9aa7aff2dadf9ed39ecd598434cc0cd2039d709a6a5c7f5b19fecb2f0256cb11` | — |
| W1-08 | merged | [#148](https://github.com/wxxb789/symmetry/pull/148) | `12a94c79a0057ac762c0b4f4e7a0af5f9b37abcb` | `contracts/goal-rf-w1-08-daemon-test-enablers.md` | `774ab112bfb41faa9738527f9ac82b45281ca0b5ddc9c1edbd63ad397b197905` | — |
| W1-09 | merged | [#140](https://github.com/wxxb789/symmetry/pull/140) | `cb88bf8eb335a546744c8653f0cf0a4cb8a1299d` | `contracts/goal-rf-w1-09-contracts-decode.md` | `a568f50c597c4b33dae61cf8c5fb3f509523f7e23edf23530c8642c34c0463b4` | — |
| W1-10 | merged | [#146](https://github.com/wxxb789/symmetry/pull/146) | `c87c9918e4f8aa09511018a4e23c42fc949d8295` | `contracts/goal-rf-w1-10-frontend-eslint.md` | `bde76ea650ee9ae14e9925b192228216eb4dacd21ada0d4357f1b44800c8d5ed` | — |
| W1-11 | merged | [#151](https://github.com/wxxb789/symmetry/pull/151) | `65869a78a600761ef782141b35c103735ec91c98` | `contracts/goal-rf-w1-11-scripts-ruff.md` | `ba4221838009264c05901594a02152a56d59e0d68575c53c10837d1b2c8e00c5` | — |
| W1-12 | merged | [#149](https://github.com/wxxb789/symmetry/pull/149) | `b89e14d722758a53cb546b63e29e2e059df0957c` | `contracts/goal-rf-w1-12-elixir-fixtures.md` | `7efee3f4e3d154685f8bbb39ec99bc48e037c3252041e3047eeef8cf9f17cf89` | — |
| W1-13 | merged | [#145](https://github.com/wxxb789/symmetry/pull/145) | `857e763b8b6c175b87e3f6413a4541d15bbb6e41` | `contracts/goal-rf-w1-13-served-doc-gates.md` | `6e36da9a0bde6946f7d13cb7516a02a8102f7b4f3ffebe4d0f3d1411cd39373f` | — |
| W1-14 | merged | [#139](https://github.com/wxxb789/symmetry/pull/139) | `90465bfb3676c896d69e3c50d3d21bf16de0fbda` | `contracts/goal-rf-w1-14-core-dead-surface.md` | `b6fe5c22b024dceafdff40b64a80c3e1804c7ff0022041a9f3b865d8adfde11f` | — |

### Wave 2 — abstraction and deduplication I

| Slice | Disposition in the program | PR | Merge commit on `main` | Contract in GDD state | Measured SHA-256 | Carry or qualification |
| --- | --- | --- | --- | --- | --- | --- |
| W2-01 | merged | [#188](https://github.com/wxxb789/symmetry/pull/188) | `a41610b271b2c1256ae7ed6bc363814ac3ad6302` | `contracts/goal-rf-w2-01-ci-test-observability.md` | `19a3585a14dbdec73dc11d97615869684ffdf98afc4ba47eeec8b7fa1cc0e904` | — |
| W2-02 | merged | [#156](https://github.com/wxxb789/symmetry/pull/156) | `1e35102b3a691a2e09ec22257a8c707e202920e1` | `contracts/goal-rf-w2-02-strict-json-decoder.md` | `5664ba93e10e7ed0f362765dee951a9fe0f9c5ed1d902bf826e403c17c5dbc6c` | — |
| W2-03 | merged | [#163](https://github.com/wxxb789/symmetry/pull/163) | `a503eab79e4bee55f48e11b26a4b42371e068ed1` | `contracts/goal-rf-w2-03-controller-plumbing.md` | `1b90df759ba0a74e20a3ea325b12b925d7d74c3e9f34d9ad237e02db07ac311d` | — |
| W2-04 | merged | [#161](https://github.com/wxxb789/symmetry/pull/161) | `c9ed23b409771bd1c04691eeca31c51781da719b` | `contracts/goal-rf-w2-04-portal-json.md` | `3d1a74ebfd60c4b6c2289f712c73a3bf4d741d9244cd77321ce9ffd85e405c31` | — |
| W2-05 | merged | [#150](https://github.com/wxxb789/symmetry/pull/150) | `bda93b11709404f04454e06565a11cd25b2be428` | `contracts/goal-rf-w2-05-schema-validators.md` | `8a09025fb7282e2109062f01b52d0edbd3a0e5682e35dd2e58e68fb16410bc6c` | — |
| W2-06 | merged | [#154](https://github.com/wxxb789/symmetry/pull/154) | `178374f553cd6d9e4ba93e19abedecac7eb689c0` | `contracts/goal-rf-w2-06-provider-support.md` | `141ced0c34408aa70dca49462ebe5aa7382e24d8b5e4056a7bfe1a239b5e885b` | — |
| W2-07 | merged | [#184](https://github.com/wxxb789/symmetry/pull/184) | `94d04e421c06c2c2ace8303e9971ea600582e54c` | `contracts/goal-rf-w2-07-mutation-id-helpers.md` | `81457307cb5794fa5a5055f4356ba3cfebf418f86bd6fad04f728faa99800395` | — |
| W2-08 | merged | [#162](https://github.com/wxxb789/symmetry/pull/162) | `891cf3a5369235784b8895b20e3af06972b2a68f` | `contracts/goal-rf-w2-08-read-model-projection.md` | `a7e5e2ba9f8368f7ca96c0c18d5fe22ff01f8886029c182cecfe053ac8c0666c` | — |
| W2-09 | merged | [#165](https://github.com/wxxb789/symmetry/pull/165) | `52bdffd25e46753136cf892a70cfa05e43bc01c8` | `contracts/goal-rf-w2-09-state-validators.md` | `425be848ff3ecb87108cb75c09460a855d775c4eb4355f571c94fd582f65b4b5` | — |
| W2-10 | merged | [#159](https://github.com/wxxb789/symmetry/pull/159) | `0fa9b705cb6a53784e82d4f397fb22ccc7e3f94e` | `contracts/goal-rf-w2-10-callback-dedup.md` | `6a3e0d49b20dc49ab26c4dd528e2b33919d2789bbd556e4f57a8d2ab1709d39e` | — |
| W2-11 | merged | [#160](https://github.com/wxxb789/symmetry/pull/160) | `3ccc62f5618fdd16b38c2c4b7d6421a95f48bdfb` | `contracts/goal-rf-w2-11-typed-errors.md` | `26edf79838eca2733b303daef72500f297aadca4414dc879544caf83cd0b26fb` | — |
| W2-12 | superseded by W2-12a/W2-12b (split at contract review) | — | — | `contracts/goal-rf-w2-12-wire-primitives.md` | `729601e88cac25d825add7cefe8309853829de6bbccbeffd686d5abd9aa752dd` | No PR for the superseded parent; see both successor rows. |
| W2-12a | merged | [#153](https://github.com/wxxb789/symmetry/pull/153) | `a1142d4e939ba92de1aa8c5b047002a715e9e7d4` | `contracts/goal-rf-w2-12a-wire-validators.md` | `ca3aa1ed9c893c096283ce1c58a7440cea7ffe4617b58b72fb134b8f7ef91833` | — |
| W2-12b | merged (2026-11-21T17:59:58Z) | [#178](https://github.com/wxxb789/symmetry/pull/178) | `c171663b6939dce46f2bcdff37fbae17c2ff0370` | `contracts/goal-rf-w2-12b-operator-client-relocation.md` | `0fa3fea017ebb6aa1e95c9d8efefb8ecf149ea0e37bc7adf28d24e32166809ef` | — |
| W2-13 | merged | [#155](https://github.com/wxxb789/symmetry/pull/155) | `36f9a887635ec89d49cce2cd13b3915a8a875a83` | `contracts/goal-rf-w2-13-harness-scaffolding-5a.md` | `4b77dc0df88344fb87eb7d6fa4b6eab22d383b0d711751cb711577988d8ff0e0` | — |
| W2-14 | merged | [#158](https://github.com/wxxb789/symmetry/pull/158) | `9ac85ac09dd3d0adca520049cf3b1bbc99bd635a` | `contracts/goal-rf-w2-14-authority-split.md` | `6888c8c4399eef637767b6c41ce2bd3672a251c4ee94d63f1c905620a929cc2c` | — |
| W2-15 | merged | [#164](https://github.com/wxxb789/symmetry/pull/164) | `c6b2c352cd60ae66c839e713fca2353d25a69f08` | `contracts/goal-rf-w2-15-served-value-module.md` | `ca8823567a30e6a484ebe6056630afd10625d1c06abe7d61fa6796343b713f66` | — |
| W2-16 | merged | [#152](https://github.com/wxxb789/symmetry/pull/152) | `9747127f2c280d4ef35672c56026e1acc2203899` | `contracts/goal-rf-w2-16-clone-aliasing-test.md` | `3ab81c75edf8dc917e709835fd4e5c25f69a8e771922d3b056e6ceee831bb6d1` | — |
| W2-17 | merged (2026-11-21T16:54:40Z) | [#186](https://github.com/wxxb789/symmetry/pull/186) | `5c4d59f5e91edf56f6f2c7f0d3dddcd45427027c` | `contracts/goal-rf-w2-17-coverage-plane.md` | `52e9e066b02dca172f3966e56a302700b8f6a848aa15f389a6748793fd455fe3` | — |

### Wave 3 — abstraction and deduplication II

| Slice | Disposition in the program | PR | Merge commit on `main` | Contract in GDD state | Measured SHA-256 | Carry or qualification |
| --- | --- | --- | --- | --- | --- | --- |
| W3-01 | merged (2026-11-21T21:52:07Z) | [#212](https://github.com/wxxb789/symmetry/pull/212) | `12de9428a4db5cbe67461ed8511c08978ea3364e` | `contracts/goal-rf-w3-01-classifier-extract.md` | `d74bd987a66fbe44758132d7188d437597bb4a37e17f064a53471b20da9514e1` | — |
| W3-02 | merged | [#196](https://github.com/wxxb789/symmetry/pull/196) | `59da44d383b080159bbf670717748f17f732a1b7` | `contracts/goal-rf-w3-02-response-table.md` | `5804751709fd05f5cabe1411bc0f516a04d628306b039e2b97cc392d000de272` | — |
| W3-03 | merged | [#192](https://github.com/wxxb789/symmetry/pull/192) | `d07617390a8974c54f6df461c7b1c40addccb330` | `contracts/goal-rf-w3-03-elixir-fixtures-2.md` | `6905ee5f867d6abbc849c73559d742f10190249eb75f2f638032675dda717bf2` | — |
| W3-04 | merged (2026-11-21T16:27:04Z) | [#187](https://github.com/wxxb789/symmetry/pull/187) | `55e40ff2cd2208f4005dc9999c38aff4753b6a6f` | `contracts/goal-rf-w3-04-probe-registry-dedup.md` | `d7f4ddb30d1b02391d3ccbb620adf81da75ee736d2fb37d9f9d38401b9c54722` | — |
| W3-05 | merged (2026-11-21T17:33:01Z) | [#181](https://github.com/wxxb789/symmetry/pull/181) | `9a01686db25c743f244a39d373714540305b1c13` | `contracts/goal-rf-w3-05-notification-fake-agent.md` | `fbd81cad1eecefb45ca6b42addb21ae9f16c732881e8e5e26f850c6459dd4081` | — |
| W3-06 | merged | [#166](https://github.com/wxxb789/symmetry/pull/166) | `7954836892f39bc8a92abe11e5efcb5b3bac3476` | `contracts/goal-rf-w3-06-witness-writer-errors.md` | `365b594325a8edb6d8bcc6ae6da1bb647b775caf50b4117f4be0d5f3ffcfa0eb` | — |
| W3-07 | merged (2026-11-21T19:36:41Z); follow-up #215 (2026-11-21T22:18:06Z) | [#200](https://github.com/wxxb789/symmetry/pull/200) | `261e84a42313cf1580a06df11b6062305cdf53d5` | `contracts/goal-rf-w3-07-state-error-causes.md` | `f605ff231cf7f69744044e652d6c893f03a189e1e6ab59f191b65a3a1a70edde` | Follow-up [#215](https://github.com/wxxb789/symmetry/pull/215) landed at `394859a9d09e7c9985f64690296ed4261dbaf3bc` under `contracts/goal-rf-w3-07b-state-error-followups.md` (current file: `5f0746f4364bf347bfe8ce33abdaba9e1506e32ce8bd83c66a6e732573730eb3`). |
| W3-08 | merged (2026-11-21T20:46:47Z) | [#214](https://github.com/wxxb789/symmetry/pull/214) | `6d428d8f79af7c5367899404dc178e854bf628d2` | `contracts/goal-rf-w3-08-unexport-state-surface.md` | `6d6c506a2143cec6e8b1e08fe8fdfc767af2e103c63319544006100a1c435082` | — |
| W3-09 | merged (2026-11-21T22:30:15Z) | [#216](https://github.com/wxxb789/symmetry/pull/216) | `e3864c1ec4690e7ef5bdd4aaa877ab940c9de833` | `contracts/goal-rf-w3-09-errcheck-app.md` | `2f5dd569bec99831a971b8e3244083f0acb0b3d54a5b5e9f79a3c3f7e3a6d43c` | — |
| W3-10 | merged (2026-11-21T20:04:23Z) | [#202](https://github.com/wxxb789/symmetry/pull/202) | `dc0aa35db83870d8fa146d53fd38bf722f654e3a` | `contracts/goal-rf-w3-10-result-dispatch.md` | `ff30bc6a02affbf07997f2d1f8123d2943b1fa711f6b3994d85cb37ac02dd043` | — |
| W3-11 | merged (2026-11-21T17:18:37Z) | [#179](https://github.com/wxxb789/symmetry/pull/179) | `f08da7a27f53eafa159d65cb4e7920a4e3b47108` | `contracts/goal-rf-w3-11-http-rescue.md` | `289ed11f4cac0fa1c00c53a6bff6b6aafb4b42f6377a334924487b92c6a56eba` | — |
| W3-12 | merged | [#190](https://github.com/wxxb789/symmetry/pull/190) | `c07849521e6bdfdf608b414ca6734a4ae0041cbb` | `contracts/goal-rf-w3-12-ui-primitives.md` | `778b09ca85cb75cc3ced3091c30bd31e9fad2a6a59786ce077d4f5f4a803f6a2` | — |
| W3-13 | merged (2026-11-21T21:24:55Z) | [#204](https://github.com/wxxb789/symmetry/pull/204) | `f1fe1e590276883415ede724dce788aa22838029` | `contracts/goal-rf-w3-13-http-boundary.md` | `85ff2a4cc7ebd1bca542dd75ac40c203157c49d731b80cd0cb7fa429bfea54ca` | — |
| W3-14 | merged (2026-11-21T18:42:59Z) | [#211](https://github.com/wxxb789/symmetry/pull/211) | `79dc08ef696bb902878976fb7b2deb589c1d1c89` | `contracts/goal-rf-w3-14-exunit-async.md` | `2f519e421ec97c97455d818028dc7792e4b47f053d600ff150e1e533bd4b6900` | — |
| W3-15 | merged (2026-11-21T22:50:01Z) | [#217](https://github.com/wxxb789/symmetry/pull/217) | `de526861313b05908c95d21dc1902a516c7ef15a` | `contracts/goal-rf-w3-15-giant-test-split.md` | `4102b31d0e6346481d2d675cb3d993595c9b700b91fcf48e62ee8498e3177f09` | — |
| W3-16 | merged | [#180](https://github.com/wxxb789/symmetry/pull/180) | `fc8e95a24ccace6646e7da099bc03e110c87ae17` | `contracts/goal-rf-w3-16-scripts-defects.md` | `c37a225e675296b0ab0200bcc9086ff62532da184dee559aa40bbc8cbada79c2` | — |

### Wave 4 — structural refactors

| Slice | Disposition in the program | PR | Merge commit on `main` | Contract in GDD state | Measured SHA-256 | Carry or qualification |
| --- | --- | --- | --- | --- | --- | --- |
| W4-01 | merged (2026-11-22T05:43:38Z) | [#234](https://github.com/wxxb789/symmetry/pull/234) | `adfe7d6ac75646f5ffb19ef33ca2c307e7ed3279` | `contracts/goal-rf-w4-01-goal-admission-split.md` | `6b4561d5cc5fca2e6c102d48a48b4c75354ffd5751b57e5e83d6825945f5f7a4` | — |
| W4-02 | merged (2026-11-21T21:39:11Z) | [#210](https://github.com/wxxb789/symmetry/pull/210) | `9f82fd8e8577f16bf7cdcc0d285829a3f1a60032` | `contracts/goal-rf-w4-02-platform-sessions.md` | `634e98c301a78c6814212e1074333ca3252e39e748e7d3b09fde07d3e544a413` | — |
| W4-03 | merged | [#193](https://github.com/wxxb789/symmetry/pull/193) | `e3d4f150942c444e7ccf6a8f0742abe409435c4a` | `contracts/goal-rf-w4-03-runner-decomposition.md` | `bd938d2616b458f0f729a8f98ca772b12a9ec9d7f8606fc3c709e7063854c321` | — |
| W4-04 | merged (2026-11-21T18:16:04Z) | [#191](https://github.com/wxxb789/symmetry/pull/191) | `52f8a34f56d150c3f6d0859fb71137e5b7e124f0` | `contracts/goal-rf-w4-04-workspace-walkers.md` | `1867e81b9d3abdee0002062a651b6b9619813dfcb933cef40cbda436e265a134` | — |
| W4-05 | merged (2026-11-21T20:31:53Z) | [#206](https://github.com/wxxb789/symmetry/pull/206) | `048cb22284538d28033598da64adbffd7c75a5ea` | `contracts/goal-rf-w4-05-linux-v2-finalize.md` | `badc739bd9725ed0e559463401ffc26c598712ca59e8060b3c65ee7cb76e0cfb` | — |
| W4-06 | merged (2026-11-21T17:47:37Z) | [#189](https://github.com/wxxb789/symmetry/pull/189) | `1cc12e420183c18917446497dfa2ffa6b09a1f1e` | `contracts/goal-rf-w4-06-provider-access-intent.md` | `f5083010aff9797676e87ff9ac12a5b21f970e83c3f82fbe5dd1516707ccc8d8` | — |
| W4-07 | merged (2026-11-22T05:16:23Z) | [#233](https://github.com/wxxb789/symmetry/pull/233) | `642928b38f5ade4e231891bc4deaa98885b3b2d0` | `contracts/goal-rf-w4-07-goals-facade-phase1.md` | `7f6b7ff8c9a8a21cc997409c2d0f5799688803f2538fe698d8967ed64f7052ea` | — |
| W4-08 | merged (2026-11-22T03:08:25Z) | [#232](https://github.com/wxxb789/symmetry/pull/232) | `d5b14b8579b708150889c76e765d856b7f8c03af` | `contracts/goal-rf-w4-08-chatpage-decomposition.md` | `1cbc754af55d262c871b8437a98540960e91cd3a4f9a3ba65194a66928799014` | — |
| W4-09 | merged (2026-11-22T06:22:42Z) | [#239](https://github.com/wxxb789/symmetry/pull/239) | `7f34d40d18656d9972c3ddc612bf6e608b2135d4` | `contracts/goal-rf-w4-09-api-reads-writes-split.md` | `029e11c8a970b06e4e57ed2f2e13aa147224d18bcc870bc2a010df6c19600587` | — |
| W4-10 | merged (2026-11-22T08:56:31Z) | [#241](https://github.com/wxxb789/symmetry/pull/241) | `c5d0a4a83539cd23d72841b28fce7af217ac2ce3` | `contracts/goal-rf-w4-10-refusal-classification.md` | `faf14766686795226136c89cc7817feb9111c8ae20b0126ea0593482d8c77a02` | — |
| W4-11 | merged (2026-11-22T01:00:36Z) | [#220](https://github.com/wxxb789/symmetry/pull/220) | `e84973a76abd46125cad08ed76710cec446388f4` | `contracts/goal-rf-w4-11-frontend-test-harness.md` | `cf36a2c64d84a89eec23ff348b07a2f89813888b2896cad93719f992c3b52aa4` | — |
| W4-12 | superseded by W4-12a/W4-12b/W4-12c (arch-decision-2 BOUND split) | — | — | `contracts/goal-rf-w4-12-go-test-doubles.md` | `991c0e3303f0c0c5abc52a6c79b4e06ef626ca1887da67fdc7a55d9771d22bde` | No PR for the superseded parent. The same file was reshaped in place for W4-12a; its measured bytes are not the pre-split parent. |
| W4-12a | merged (2026-11-22T11:27:37Z) | [#244](https://github.com/wxxb789/symmetry/pull/244) | `2db5ed0ceed2c0e73629eff3dbdbac279a5e7061` | `contracts/goal-rf-w4-12-go-test-doubles.md` | `991c0e3303f0c0c5abc52a6c79b4e06ef626ca1887da67fdc7a55d9771d22bde` | The reshaped W4-12 file is the [plan’s contract](../plans/2026-11-22-rf-w4-12a-journal-store-plan.md). |
| W4-12b | merged (2026-11-23T02:13:11Z) | [#257](https://github.com/wxxb789/symmetry/pull/257) | `f04487736a30bccdc30ace6c40ecfd288fd45e05` | `contracts/goal-rf-w4-12b-app-fault-store.md` | `e87b2db75f2082a594d5d0d3557b8349fc4b8d495c1c21d3a52568844630597e` | — |
| W4-12c | merged (2026-11-23T07:21:43Z) | [#263](https://github.com/wxxb789/symmetry/pull/263) | `e13450bc03499a62e77b125ac02596cdb433ce05` | `contracts/goal-rf-w4-12c-process-recorder-port.md` | `7070392d8a33abebf9604ca20711c56bebb878db79d3e7fb19a7750f8c1cc3df` | — |
| W4-13 | merged (2026-11-23T12:39:21Z) | [#267](https://github.com/wxxb789/symmetry/pull/267) | `2c8c419e886df1407436647fd53296eb79cba1e7` | `contracts/goal-rf-w4-13-go-wall-clock.md` | `735afaf3d229d2f6f36b9dc84888390c238864f14fea05080d90d1bf4541cf49` | — |
| W4-14 | merged (2026-11-21T20:16:14Z) | [#205](https://github.com/wxxb789/symmetry/pull/205) | `105d6eda5aa8a93d4275dd474ebf3eb717b7a649` | `contracts/goal-rf-w4-14-browser-fixtures.md` | `666fb9626242901a2d03668a157e527d10596bf402e836b05179c539b67e5613` | — |
| W4-15 | superseded by W4-15a/W4-15b | — | — | — | — | No PR or surviving parent contract: W4 reconcile E3 deleted the parent file on split; see W4-15a and W4-15b. |
| W4-15a | merged (2026-11-22T01:41:50Z) | [#222](https://github.com/wxxb789/symmetry/pull/222) | `4fdea989a698a96eb01d90a8729e6e8a54457883` | `contracts/goal-rf-w4-15a-jsonl-decoder-leaf.md` | `4e27f7ea65424069571de4ecf46e7cba4819df3f979eb6fb8497463ce6620b78` | — |
| W4-15c | merged (2026-11-22T05:42:58Z) | [#236](https://github.com/wxxb789/symmetry/pull/236) | `2f187ab45bc11ab36aa72396da7fa52661a9f7b6` | `contracts/goal-rf-w4-15c-claude-candidate-relocation.md` | `efa06bef8f8cbbf51d063a859f6921a6d61f260285f13d1351fc7b4c093dae65` | — |
| W4-15b | merged (2026-11-22T11:56:03Z) | [#243](https://github.com/wxxb789/symmetry/pull/243) | `b6c7c38397f41d99a0a1e4956e9fb8aaa8977a98` | `contracts/goal-rf-w4-15b-staged-driver.md` | `6f4b949e520480756dfad0120713cd5c41aff2f6e42a0eedc26de070bb65eb34` | — |
| W4-16 | merged (2026-11-22T02:34:45Z) | [#224](https://github.com/wxxb789/symmetry/pull/224) | `403142114adab9b58e45fc2809fc91f142680e1b` | `contracts/goal-rf-w4-16-python-test-harness.md` | `25e0c60765a041de053afb423f4809c32da85fc4c3858601fb398a6887f503fa` | — |
| W4-17a | merged (2026-11-21T17:06:43Z) | [#201](https://github.com/wxxb789/symmetry/pull/201) | `f70553bf4ce3219c1bf829b8905d8155cf4db893` | `contracts/goal-rf-w4-17a-command-queue-module.md` | `ce94c24112ae54d29ee5fbeaa8bcb683f4f7fc88c0de9f2e322c4c3e689e794a` | — |
| W4-17b | merged (2026-11-21T22:06:09Z) | [#213](https://github.com/wxxb789/symmetry/pull/213) | `3f73cc733fc50483e34ffbee7e94e70f857d5580` | `contracts/goal-rf-w4-17b-run-lifecycle.md` | `14daab07afe99a757de106ed360ac1d57be8c7ae89b32a66468c07db13ba1fc2` | — |
| W4-19 | merged (2026-11-21T19:11:57Z) | [#197](https://github.com/wxxb789/symmetry/pull/197) | `691119ea5b30e51bdc087b01be594fd8233af6b5` | `contracts/goal-rf-w4-19-linuxpreflight-package.md` | `074acb9c20c3a3478c687634fa18eeb083916f9e1ec6c60258dbaaf21d898025` | — |
| W4-20 | merged (2026-11-21T18:57:25Z) | [#198](https://github.com/wxxb789/symmetry/pull/198) | `138e633f4f68d66d406026490fa3f16015cc77f0` | `contracts/goal-rf-w4-20-linux-gate-protocol-split.md` | `af808c602be84795bcc3f2132925dfa44736c5a9bd58e714973b188d7cf6cf46` | — |
| W4-21 | merged (2026-11-23T00:15:33Z) | [#255](https://github.com/wxxb789/symmetry/pull/255) | `ff18add1fadae5ac646979f10d5abfa4bab568e2` | `contracts/goal-rf-w4-21-state-domain-journals.md` | `f7a9824ea48b4417aa486d3c0f32fe1e65c69de8ab2aef34cdfe893f675307cb` | — |
| W4-22 | merged (2026-11-23T10:50:17Z) | [#266](https://github.com/wxxb789/symmetry/pull/266) | `b9d4b4a4cfff1467ce9bbd24c127107c884fd077` | `contracts/goal-rf-w4-22-response-loss-seal-consumer.md` | `a51e61d3d935994585aeee95119654d00560dcb1a150c57ddcd5595a3c75b70d` | — |
| W4-23 | HOLD — stub; drafted after W4-12c merges and re-measures (O1/O3); arch-decision-2 BOUND; conductor approval | — | — | `contracts/goal-rf-w4-23-linuxv2-journal-view.md` | `5decc0e1fc54a2d4717499a2a365717c723c1a04d21fafb20d02ffdb80e8451c` | No PR; no TODO carry. The contract now records NO SLICE, not a dispatch hold. Reopen only on new current-head evidence of an invariant that would be duplicated without the proposed module (R0). |

### Wave 5 — high-risk programs and A-slices

| Slice | Disposition in the program | PR | Merge commit on `main` | Contract in GDD state | Measured SHA-256 | Carry or qualification |
| --- | --- | --- | --- | --- | --- | --- |
| W5-01 | merged (2026-11-22T00:03:06Z) | [#219](https://github.com/wxxb789/symmetry/pull/219) | `cca92284dfaaddf797b7b99ace759a9722f9b614` | `contracts/goal-rf-w5-01-witness-converge-in-place.md` | `312a8fe71b15278a84fb73ddc94032affad9835218fe0421ba8a9fe3747f61b8` | — |
| W5-02 | blocked (D3) | — | — | `contracts/goal-rf-w5-02-containment-v2-mandatory.md` | `616dd7c4e36a92e0b723146452a0065961d8b95d4333d7a0635188e8371d8f97` | No PR. TODO: “Linux v2 owner hosts under the Ubuntu AppArmor userns restriction”; owner-approved design amendment and green dispatched acceptance for each kind’s exact binary on a qualifying host. |
| W5-03 | merged (2026-11-22T15:09:37Z) | [#249](https://github.com/wxxb789/symmetry/pull/249) | `cbe4910eeda920dac1658db204dce6d45bf1a47a` | `contracts/goal-rf-w5-03-selected-project-hook.md` | `cfe9a8a5145a63819657031a8b9a10d2eac5610d849b2011db8c8ab061ceb214` | — |
| W5-04 | merged (2026-11-22T16:47:40Z) | [#251](https://github.com/wxxb789/symmetry/pull/251) | `956ff4f64446f7b29b6e5e46a429aba3d49a3110` | `contracts/goal-rf-w5-04-goal-settle-wait-budgets.md` | `88c41acd5295e1d732db85d975378ce795cd87850fd11d4283e9fc9db41a1234` | — |
| W5-05 | merged (2026-11-22T03:20:32Z) | [#225](https://github.com/wxxb789/symmetry/pull/225) | `108b2d2b921e86f8ac9526acc61771a6cdf38169` | `contracts/goal-rf-w5-05-error-reason-coverage.md` | `cd246ad81d4dcf0c58da656259b0f368067b491d72bf59574624f7c60e7322d1` | — |
| W5-06 | merged (2026-11-21T19:24:21Z) | [#199](https://github.com/wxxb789/symmetry/pull/199) | `8fc5e338f6acc63732274b515737ca0e07ab9bdf` | `contracts/goal-rf-w5-06-test-only-seam-removal.md` | `18c43349ae51a75a03dbcc14eafffd20b7158bce876bc3ed75c8d6409dc8e4d7` | — |
| W5-07 | dropped (W5 reconcile, decision D) | — | — | `contracts/goal-rf-w5-07-descendant-monitor-state-machine.md` | `46fa99bd96ff75ee537f46f39e3e2cc209d606c0e932bb4d25a32a9d51714f00` | No PR or slice-specific TODO carry. Drop reason: `endsMonitor()` already satisfies the predicate; the re-scope cannot compile in the owned set. No unblock; code remains the deferred live path. |
| W5-08 | merged (2026-11-23T00:29:32Z) | [#254](https://github.com/wxxb789/symmetry/pull/254) | `6d55c57532cf3c5579bebcd5580658e3ca08764d` | `contracts/goal-rf-w5-08-jsdom-browser-split.md` | `6071b85e853e159eb93949eac238ea464726f3a61518c9af53803f9afa7116d5` | — |
| W5-09 | merged (2026-11-21T19:50:33Z) | [#203](https://github.com/wxxb789/symmetry/pull/203) | `0132bd2beda3c644e7e705e066fb953c31659179` | `contracts/goal-rf-w5-09-platform-dead-helpers.md` | `8f32d6cdb5df6ded176aa504bbc44068e113dcee786bfc8396455f7df67aacc2` | — |
| W5-10 | merged (2026-11-23T15:15:30Z) | [#271](https://github.com/wxxb789/symmetry/pull/271) | `668e75de6b376eb4205c11256228778003497d0a` | `contracts/goal-rf-w5-10-harness-capture-fixtures.md` | `178617d24220ffeeb4228f4f9014711a96f7ee8926c4f9a04d3a89755b30b107` | — |
| W5-11 | merged (2026-11-22T05:29:43Z) | [#238](https://github.com/wxxb789/symmetry/pull/238) | `b9eddc902bd21811b9162c05b25c7c27fcedb3da` | `contracts/goal-rf-w5-11-source-subject-single.md` | `013f28dead6bd002300007e10fceb4504e88254113c7ec68076ba665f517c4c9` | — |
| W5-12 | merged (2026-11-22T11:42:16Z) | [#242](https://github.com/wxxb789/symmetry/pull/242) | `333c572c1cd4ea50972a914ade043a657dd7d7c6` | `contracts/goal-rf-w5-12-model-routing-split.md` | `1e2fce8a6a9edbdf08f158509a2f55eca5fd64c40fe89da8f40ecae36b0ec0f5` | — |
| W5-13 | dropped (W5 reconcile, decision G) | — | — | `contracts/goal-rf-w5-13-st1005-genuine-case.md` | `247eff2d8eb41c9f1ab5860c7f75e1259265f1507105105a264a18002801f03b` | No PR. TODO “Comment-policy sweep: debt the deleted comments recorded” carries ST1005 debt, not the drop as an open slice. No unblock; disputed optional premise and churn rejected; exclusion stands. |
| W5-14 | merged (2026-11-22T16:34:52Z) | [#248](https://github.com/wxxb789/symmetry/pull/248) | `4f792a74ff23448779b683e2e45d2913b26b8f20` | `contracts/goal-rf-w5-14-goals-concepts-phase2.md` | `c27b6d7733345c50b7d4c4c42d75e23e7cc93862021251cee2667abecd8f496f` | — |
| W5-16 | merged (2026-11-23T10:14:21Z) | [#265](https://github.com/wxxb789/symmetry/pull/265) | `126b435eafc100f6b2998026897f3d8ec4d45861` | `contracts/goal-rf-w5-16-codex-adapter-concepts.md` | `d8a5e8271149434d5acb66e019848abe534dca433baacdee45a3a150f8c38679` | — |
| W5-18 | merged (2026-11-23T00:56:49Z) — after the `docs/design/core.md` amendment (#246, 2026-11-22T13:31:59Z) | [#258](https://github.com/wxxb789/symmetry/pull/258) | `a9304f18584e2c9d1180ee73a5b094fbb4f60526` | `contracts/goal-rf-w5-18-orchestration-concepts.md` | `bb3bef6dd7d890d732ad46e43639f2ff0e6c4f364e646d7356b0dcbe3222253e` | Design prerequisite [#246](https://github.com/wxxb789/symmetry/pull/246) landed at `66bc9dcb5bc5a2012f16480dbb4c6e13e4f34283`. The PR-pinned revision was recovered; see Contract revisions below. |
| A4 | merged (2026-11-21T21:11:57Z) | [#209](https://github.com/wxxb789/symmetry/pull/209) | `6d21e7346e4d197f3fbe1d7f4739fe37487f8e0c` | `contracts/goal-rf-a4-core-work-item-eligibility.md` | `0db7cf3edd483e3c2cea5769d11eb7cbda4274141b6a8642974e40e6d95dd2e9` | — |
| A5 | merged (2026-11-22T10:17:47Z) | [#245](https://github.com/wxxb789/symmetry/pull/245) | `42afb56c7d164455238426ea18157e58457e31d9` | `contracts/goal-rf-a5-frontend-query-keys.md` | `69e823732a3ea82391bd668350e9b14ed27bfe8ac00994255e656a6c856ca9f7` | — |
| A6 | merged (2026-11-22T17:01:17Z) — owner ruling L2=b (PR body) | [#250](https://github.com/wxxb789/symmetry/pull/250) | `540263924ecb7c2d9d0a2410d249c37bb695992c` | `contracts/goal-rf-a6-contracts-strictness-corpus.md` | `932d8742dd6099ed331a5e3fbd3de3b93ddf3237d0ca38a2153b857a2aa31e6c` | — |

### Wave 6 — tail micro-waves (W6-13 and W6-14 landed)

| Slice | Disposition in the program | PR | Merge commit on `main` | Contract in GDD state | Measured SHA-256 | Carry or qualification |
| --- | --- | --- | --- | --- | --- | --- |
| W6-01 | merged (2026-11-22T04:53:22Z) | [#237](https://github.com/wxxb789/symmetry/pull/237) | `837dd974e93cbdf9acf0e276f7cd8cebd6b24267` | `contracts/goal-rf-w6-01-ci-structure-finalize.md` | `f72e9c5b48557b08aa4b3b33b15d5f3236ff5357d8ff7e356f7792004ddda25f` | — |
| W6-02 | merged (2026-11-23T05:52:55Z) | [#260](https://github.com/wxxb789/symmetry/pull/260) | `55ecd76a61c26092b2bf0e97cbcb36d410cf5f22` | `contracts/goal-rf-w6-02-browser-spec-wiring.md` | `06c62607230ac0ce37a46d6088d39802572415922efa496282cc917890927a6a` | — |
| W6-03 | merged (2026-11-23T14:30:39Z) | [#269](https://github.com/wxxb789/symmetry/pull/269) | `6369546b0bdf86534f241728a067f85de046fd85` | `contracts/goal-rf-w6-03-gotest-binary-fork-removal.md` | `34f5e8d9ce187eeb937215e5526a09bcc5ef943d66ea44aa10f3e2e9b97bbb04` | Historical HOLD cleared after W4-12c supplied the Recorder query and the contract was re-drafted; W4-12b preceded W4-12c. The wave row records the merge, not a carry. |
| W6-04 | Phase 1 merged (2026-11-26T07:14:05Z) — Windows surface promoted behind the pinned PE; Linux admission remains fail-closed pending a green dispatched `opencode_native_health` row | [#298](https://github.com/wxxb789/symmetry/pull/298) | `ff0975a714d64e926190e3a937496a63e0d5ec86` | `contracts/goal-rf-opencode-phase1.md` | `f4cd3b635c210c6bde5e98e7270bd7c115acf26b07e17b806bf2e4ea6211b51e` | TODO “rf-acc-pi-durability-matrices: pi-evidence residual”; Linux needs a green dispatched `opencode_native_health` row. Phase 0 landed separately in [#288](https://github.com/wxxb789/symmetry/pull/288) at `bcb674af8a10f71e292b044c70e6e6ac09de7b4e`; The mapped contract is for Phase 1. |
| W6-05 | blocked (D3) | — | — | `contracts/goal-rf-w6-05-containment-legacy-deletion.md` | `939d74bc809c1f7f4fb110e32c7a8d1b0f28fb25560ffb8803cfe2f56d52dd7f` | No PR. TODO “Refactor program: blocked and held carries” records W5-02’s amendment, green per-kind acceptance and the phase-1 soak. W5-07 was dropped; its monitor code stays the deferred live path. |
| W6-06 | 06a merged (2026-11-22T15:53:05Z); 06b not dispatched (no PR) | [#252 (06a)](https://github.com/wxxb789/symmetry/pull/252) | `6148ba6ddb7b9918a5ea5ed40df434a30953c691` | `contracts/goal-rf-w6-06-cmd-launcher-extraction.md` | `49dea070303f1ba6671b7a4e2090a55016714edb1c1970f8630134f95ecce0a9` | No PR for 06b. TODO “Refactor program: blocked and held carries” records HOLD and question 2. The 06b contract requires a green live acceptance run on a qualifying host, not just off-host seam tests. |
| W6-07 | merged (2026-11-23T04:07:25Z) | [#261](https://github.com/wxxb789/symmetry/pull/261) | `764c653eac7320a7c4e8dde4584fa2625a6d4383` | `contracts/goal-rf-w6-07-frontend-route-splitting.md` | `b37d95a6537bbad04000d176b3bd1e923021a2d724d21a3eed9a806fd7693ce2` | — |
| W6-08 | merged (2026-11-22T03:32:44Z) | [#231](https://github.com/wxxb789/symmetry/pull/231) | `9e36058619565813227181e0302b7f6794efb352` | `contracts/goal-rf-w6-08-protocol-dead-envelope-family.md` | `ea9a35d298be1996be40406a57be9426d2be211a9b6bb950cf18474f08594730` | — |
| W6-09 | merged (2026-11-23T09:08:03Z) | [#264](https://github.com/wxxb789/symmetry/pull/264) | `cafd548885521accfb2c4fc05800e54a7fe0db5c` | `contracts/goal-rf-w6-09-goal-attention-unavailable-removal.md` | `aaa29c6fe812e703ef38f2995966889f8caccc197ed7c8c91acdd1b52a0484ca` | — |
| W6-10 | merged (2026-11-24T01:26:56Z) | [#274](https://github.com/wxxb789/symmetry/pull/274) | `f731e04eb9e103184d51c9930a4c99a598741fca` | `contracts/goal-rf-w6-10-elixir-lint-coverage-flips.md` | `f51fe890b22cab6d748874bc69c33d60361130ea808731c1207e9183c8ead974` | — |
| W6-11 | merged (2026-11-23T13:44:14Z) | [#268](https://github.com/wxxb789/symmetry/pull/268) | `95d1df45e07bb8b4383732b8b394354607f3d2df` | `contracts/goal-rf-w6-11-styler-jscpd.md` | `88aa047373f245d72f5eb2855fc0f9347f94fc5b7dbd327fa7b69168b6d53cf7` | — |
| W6-12 | split recorded at the W6 reconcile; both halves delivered in #275 (2026-11-24T04:52:28Z) | [#275](https://github.com/wxxb789/symmetry/pull/275) | `9d113eb6f53606eccd86dd37b62ebdf96a36b041` | `contracts/goal-rf-w6-12-wall-clock-ratchets.md` | `9d69d16bde4a9033b83808fdfb176ea0e51b6bbfd189c02f5599d35d9b499bc3` | Parent name retained; landing and evidence use one contract for both halves. |
| W6-12a | merged (2026-11-24T04:52:28Z) | [#275](https://github.com/wxxb789/symmetry/pull/275) | `9d113eb6f53606eccd86dd37b62ebdf96a36b041` | `contracts/goal-rf-w6-12-wall-clock-ratchets.md` | `9d69d16bde4a9033b83808fdfb176ea0e51b6bbfd189c02f5599d35d9b499bc3` | No separate a-contract found; the landed plan and evidence use the shared W6-12 contract. |
| W6-12b | merged (2026-11-24T04:52:28Z) | [#275](https://github.com/wxxb789/symmetry/pull/275) | `9d113eb6f53606eccd86dd37b62ebdf96a36b041` | `contracts/goal-rf-w6-12-wall-clock-ratchets.md` | `9d69d16bde4a9033b83808fdfb176ea0e51b6bbfd189c02f5599d35d9b499bc3` | No separate b-contract found; the landed plan and evidence use the shared W6-12 contract. |
| W6-13 | merged (2026-11-30T16:32:01Z) — squash `84c2ca00…` of head `bb559a08…`; the R-side quoted-key row the inline review forced is appended as RG-9 and bound **after** landing by an independent review (`ReviewLockKey`: SHIP-WITH-NITS, no code defect) | [#329](https://github.com/wxxb789/symmetry/pull/329) | `84c2ca0042f2de26a1df5c8959288bf221f0c456` | `contracts/rf-lockfile-registry-gate.md` | `0d9b4d9696b7b0de1addfff9c0a447296cbafcbc9e58e1123fcd86a543b74cfd` | Wave status updated in #335. See Contract revisions below for the distinct dispatch and reviewed bytes. |
| W6-14 | delivered; T2 bound; landed at `11c088e0c43e7e3e00d2ccbc159d93aa392755ce`; CI run `46257709898` succeeded for landing head `2b1e1fae88c928ec9641ba6687e445ae9abb4b3b` (`control` and `coverage-control` passed) | [#321](https://github.com/wxxb789/symmetry/pull/321) | `11c088e0c43e7e3e00d2ccbc159d93aa392755ce` | `contracts/rf-w6-14-router-invalidation-coverage.md` | `fec2ef9d91ec6f23b66fe958dc7775fb250a91c62cdd45e46f53ca4c9d54e66e` | Historical dispatch text and later T2 binding are different artifacts; see Contract revisions below. |

### Contract and PR evidence outside a single wave-table row

| Scope | PR | Merge commit on `main` | Contract in GDD state | Measured SHA-256 | Qualification |
| --- | --- | --- | --- | --- | --- |
| W6-04 former D1 park | — | — | `contracts/goal-rf-w6-04-opencode-keep-freeze.md` | `4e17d1bf506cd4e61b075b5808dc3c341ca861121ce2f356638cc191833303cd` | Superseded by Q6=F2; no PR under the keep-and-freeze contract. |
| W6-04 Phase 0 | [#288](https://github.com/wxxb789/symmetry/pull/288) | `bcb674af8a10f71e292b044c70e6e6ac09de7b4e` | `contracts/goal-rf-acc-opencode-reeval.md` | `0f6289dead56119857f3fe3af1711c33e8b2d3d7a23ed85a7b0fa4ffe7dab3fd` | Re-anchor of 2.4.1; not Linux admission. |
| W6-06a | [#252](https://github.com/wxxb789/symmetry/pull/252) | `6148ba6ddb7b9918a5ea5ed40df434a30953c691` | `contracts/goal-rf-w6-06a-launcher-move.md` | `e9c170b667da99079ca4ad52ace4ab4c1981144945e39246af8b53e6f259c4d6` | Move only; the parent contract is not the 06a dispatch contract. |
| W6-06b | — | — | `contracts/goal-rf-w6-06b-launcher-seams.md` | `9ffce34613fa5e74389913dc74f038efaee30cce305bf9a5949f5f9afd932b59` | HOLD, no dispatch; contract names a green live acceptance run in addition to the off-host tests. |
| Comment-policy sweep | [#223](https://github.com/wxxb789/symmetry/pull/223) | `ae4b345f729b7088023bc3da7c356b683e3926e7` | `contracts/goal-comment-policy-sweep.md` | `951587f6a97864c849bddd46cbc3ffff7ccd52b9fdae2deeb006aa62ca865bd6` | Program-wide amendment-log item, not a wave-table row. |
| W3-17 | [#262](https://github.com/wxxb789/symmetry/pull/262) | `e1d64a8c338a3cfb9268df931055029c32cab47a` | `contracts/goal-rf-w3-17-migration-tests-async.md` | `6e9e61abeae994efe1334486f7e161daffb267f18fcb48204a3866c3cc5d6ed5` | Attribution only; not registered. |
| W5-02a | [#256](https://github.com/wxxb789/symmetry/pull/256) | `dc9c39993e7264f5589778e5c06f96aedad5ed4b` | `contracts/goal-rf-w5-02a-acceptance-matrix-extension.md` | `692e18ca7dc53aede5db10615eeb99135824d135830422c6201d1804e8577c56` | Attribution only; not registered and not W5-02 or D3 acceptance. |
| A3 | [#273](https://github.com/wxxb789/symmetry/pull/273) | `5599a0b7ee0bfafbf8c621011cb775424ebd5d52` | `contracts/goal-rf-a3-adapter-policy-kind-vocabulary.md` | `41155554c2e5a1d864d359743b491589b6f13a4084c1fadd1f563577e9004052` | Attribution only; not registered. |
| K4 | [#253](https://github.com/wxxb789/symmetry/pull/253) | `2ec47dd1a7b6b37493316a9b775ad2c2a53f6180` | `contracts/goal-rf-k4-schema-stripped-map.md` | `cb0ea5438e1cb885a0010640985cfa22276773336f40dc27fee1112c2dd4a5b9` | Attribution only; not registered. |

The November 28 factual-attribution amendment withheld registration of W3-17, W5-02a, A3 and K4.
Their PR bodies lack a dispatch-contract digest; the measured current files do not establish
historical binding. The pre-split W4-15 disposition is documented in
`refactor/w4-contract-reconcile-b.md` (SHA-256 `eedd4151d9b357b5625884da7d5a40516861cdb58b9cc9d949358949d6ec958a`).

## Contract revisions

The goal says each slice PR body carries its dispatch contract digest. The body check did not
corroborate that as a general rule: among the mapped wave deliveries (including W3-07's follow-up
and the later W6-13), the bodies of #197, #258 and #329 identify a contract digest; #321 identifies
both a dispatched-text artifact and a later bound contract. The other delivery PR bodies did not
supply a dispatch-contract SHA-256. A digest of a diff, test, binary or acceptance receipt is not a
contract digest. A measured working-file hash with no independent dispatch pin is inventory, not
proof of which bytes governed landing.

### Architecture decision 2

The manifest cited in the amendment (`refactor/arch-decision-2-contracts.tsv`) hashes to
`46d43fc5604da856f21d4a66c438dbb57a39775677ae79a7c0e83016208a57a8`, matching the goal. All 29 named live
files differ from their snapshot rows. In **23** cases a byte prefix of the live file (with its original
final LF, before later sections) reproduced the manifest digest exactly. **Six** snapshot revisions were
not recovered from those files: W4-23, W4-13, A6 and W6-03, and — in the same sense — **W5-18**
(`2abe966f…`) and **A4** (`ee0b6ff8…`), whose cited values are the manifest's own row values and were
**not** reproduced from a byte prefix of any live file (the prefix W5-18's own section below reproduces
is the later `3d6bed26…`). See their current-file hashes above; the manifest's historical row values do
not bind those current bytes.

| Contract at the architecture snapshot | Snapshot row value, and how it was reproduced |
| --- | --- |
| `contracts/goal-rf-w4-17a-command-queue-module.md` | `44847cdaad732a980d113581f3c74c74ee318128a0317e7c35095380c7fe21d2` |
| `contracts/goal-rf-w4-19-linuxpreflight-package.md` | `b5a2176e7ca6a20b9424303c2ca026ea653cbe1daf84391d6d6f4ca97cbaafba` |
| `contracts/goal-rf-w4-20-linux-gate-protocol-split.md` | `a307b23601a9db5ffed97193da33c2554260229774621060e6951d493159c23f` |
| `contracts/goal-rf-w4-17b-run-lifecycle.md` | `1c3a945f01f7f554a9fdcb81a3c52a678ca47e0c29bff443fd603037df229645` |
| `contracts/goal-rf-w4-01-goal-admission-split.md` | `940cd3174d79a22b70c9e3009ad1fc2f4474dc91c174f083b25e4361dd5c238b` |
| `contracts/goal-rf-w4-12-go-test-doubles.md` | `620aaba04a30138aad0a79e900ad7a2611a65707db48429bba4508409432f60f` |
| `contracts/goal-rf-w4-12b-app-fault-store.md` | `9e093dee25f6231c58dc275702dc18801c5aa2337888c14dad3886da153dec0b` |
| `contracts/goal-rf-w4-12c-process-recorder-port.md` | `9e74ac27ead464eb245a452f11f10dd3b5f3da4f70949b19696ae9a4441ae344` |
| `contracts/goal-rf-w4-22-response-loss-seal-consumer.md` | `b081e0d530bbe6f31488b52d0eb3ee38e0a05341ad643b3f51b321dc19341167` |
| `contracts/goal-rf-w4-15c-claude-candidate-relocation.md` | `a21cf2868e95e11586bbdb949ec79313b9deef52fc21e0c3f21a2eb72d66d2eb` |
| `contracts/goal-rf-w4-15b-staged-driver.md` | `31e27edc68a8f37902393659df2fe892c478969596b098fc316309171ead2be7` |
| `contracts/goal-rf-w4-07-goals-facade-phase1.md` | `d5d79b769d72930625572d9522af67551f286227b0f87539b6c31dfc46e03249` |
| `contracts/goal-rf-w5-14-goals-concepts-phase2.md` | `0a85df34402db6e6bfd6e98c6e417a2699f93ef1f1451b8daf1b5c89be71ed10` |
| `contracts/goal-rf-w4-21-state-domain-journals.md` | `ed595d8c45cfe3758bd888339f4be184354f849d93a19517647f17d11508d302` |
| `contracts/goal-rf-w4-18-orchestration-concepts.md` | `ff3eff3d77028f80adc98c717a626c83e4c33fa13eec6346d6340111ec103765` |
| `contracts/goal-rf-w5-18-orchestration-concepts.md` | `2abe966ff0cf3d2a32943fec8925045475c3ef80edb22937a9ef172565b2d3de` — **manifest row value only; not reproduced from a live byte prefix** (see the paragraph above) |
| `contracts/goal-rf-a4-core-work-item-eligibility.md` | `ee0b6ff80c5ca75a69954631dc93648baeaf27eb37d7c6122deb5f96ee526ab7` — **manifest row value only; not reproduced from a live byte prefix** |
| `contracts/goal-rf-w5-16-codex-adapter-concepts.md` | `0a6d52be861bf97b4eb27a9e939a5ff47403b280bcedbbb342b894278c3c0127` |
| `contracts/goal-rf-w5-03-selected-project-hook.md` | `bfd8cc32aa47c8a586ab63045d60d75672cdf1a01ba68f47bf8ed0d5f0425ef2` |
| `contracts/goal-rf-w5-04-goal-settle-wait-budgets.md` | `00664ecde7788aea2cf27ea3c4aa32f66752ccced8a7c718a77d56c8d64ed54b` |
| `contracts/goal-rf-w6-01-ci-structure-finalize.md` | `a60cf78eb204da41bff184cbfd6fd95bcfe854a896c499dc818c0cf1d09a1900` |
| `contracts/goal-rf-w6-06-cmd-launcher-extraction.md` | `5e33b2f2f07b5224b0ce8d0f664b23fbd8b8fd3583163dc63337ba0aca9aa8dc` |
| `contracts/goal-rf-w6-09-goal-attention-unavailable-removal.md` | `8e7fa48edfd5b65fe1190d6eb3fa6aa080facebe06506d702eedb8a24f047a3a` |
| `contracts/goal-rf-w6-10-elixir-lint-coverage-flips.md` | `d503bf03883d72f5717ca978c68c356a58c044fd91eb7e609993134d2e7d6b06` |
| `contracts/goal-rf-w6-12-wall-clock-ratchets.md` | `2350d3a205cab1c813dc45ddfc64391cd0da3239c6f20323aab0235978625d36` |

- **W4-19**: the measured snapshot above matches #197's bound contract citation, not the live file.
- **W5-18**: #258 names a later revision than the architecture snapshot. Its digest
  `3d6bed26be1ec8ac712f126e833800c6a2d7a831c659dc01792eda7f699442f6` was reproduced on a prefix of `contracts/goal-rf-w5-18-orchestration-concepts.md`
  before the final section. It differs from both the snapshot and the live file.

### W6-13 and W6-14

| Slice | Revision and state-root evidence | Measured SHA-256 |
| --- | --- | --- |
| W6-13 | Original dispatch: `findings/0010-w6-13-contract-D-dispatch-copy.md` (126,645 bytes; matches #329 and the goal's dispatch citation). | `b097b1fbbd18526b3d76ae00ced48f709d0d1cdccba5cb50b3749e09abe8b0c5` |
| W6-13 | Post-landing review: `D_verified`, reconstructed by applying `findings/0010-w6-13-contract-D-verified.diff` to the dispatch copy (129,903 bytes). | `bcade1bf590e8ecb376280eedde421864776caaa12f9240f1e41d52f5a99df38` |
| W6-13 | Post-review row amendment: `contracts/rf-lockfile-registry-gate.md` (131,157 bytes; reproduced by applying `findings/0010-w6-13-contract-D-verified-amended.diff` to the dispatch copy). | `0d9b4d9696b7b0de1addfff9c0a447296cbafcbc9e58e1123fcd86a543b74cfd` |
| W6-14 | Historical dispatch: `findings/0010-w6-14-dispatch-text.md` (matches #321 and the goal). | `d0d280262593603e3d1a4e1c6c62516d91085df86894a06054a72f7c1b5f923a` |
| W6-14 | Later T2 binding: `contracts/rf-w6-14-router-invalidation-coverage.md` (matches #321 and the goal; this file was not the dispatch). | `fec2ef9d91ec6f23b66fe958dc7775fb250a91c62cdd45e46f53ca4c9d54e66e` |

#329 landed before the independent review bound its quoted-key change. The later review applies to
that landed tree; it does not retroactively meet a pre-merge gate. #333
(`fb5e004fccfd9cbc61c47825bb45b22ff935c20e`) corrected the amendment to record that timing and cite
`findings/0010-w6-13-t2-post-landing-binding-receipt.md` (SHA-256
`7119cd524baa46f65e9bc119753735693235d855635f178b387c38b831cc4c9a`). The
pre-amendment W6-13 digest quoted by the goal and #329 refers to an earlier file revision whose
bytes were not obtained here, not to any of the three measured W6-13 revisions.

## Done when

| Goal requirement | State at the source snapshot | Evidence |
| --- | --- | --- |
| 1. Every non-blocked, non-parked, non-optional slice is merged, or dropped with reasons in the amendment log and its contract. | W6-13's wave status now matches its landing; W4-23's disposition remains an open mapping question. | See the wave tables, W5-reconcile decisions D and G, W4-23's NO SLICE outcome, and the T1 refresh in #335. The four attributed, unregistered PRs are not counted as table slices. |
| 2. Every lint and coverage gate is live per its staging, with a named owner or a counted carry. | Owning slices or counted TODO carries located, within the measured configurations below. | #336 (`b85dabb4633a857e0c905a7bdfc4110eaec01c81`) records the unowned-gate counts and their provenance. The actionlint count excludes both integrations; skipped or advisory checks are not blocking passes. |
| 3. W5-02, W6-04, W6-05 and W6-06 have TODO carries with unblock conditions. | All four carries located; this does not establish that any unblock condition is met. | #336 (`b85dabb4633a857e0c905a7bdfc4110eaec01c81`) adds W6-05 and the W6-06 hold, including 06b. W5-02 and W6-04 retain their earlier entries. |
| 4. Map all slices to their PRs, merge commits and binding contract digests; independent review and an owner verdict precede archival. | Mapping assembled with explicit provenance gaps; independent review of this record and owner verdict not recorded here. | Wave tables, contract revision evidence and limitations above. The review subject is the published PR head. |

### Gate and counted carry findings

#336's [TODO counts](https://github.com/wxxb789/symmetry/blob/b85dabb4633a857e0c905a7bdfc4110eaec01c81/docs/TODO.md)
cite [CI run 46469369563](https://github.com/wxxb789/symmetry/actions/runs/46469369563) at
`fb5e004fccfd9cbc61c47825bb45b22ff935c20e`. The CI counts below were checked against that run's
job logs. The local Ruff cross-check is attributed separately to #336; no linters were run for
this refresh. These counts describe the cited run and configurations, not a later measurement.

| Gate | Workflow and owner at the source snapshot | TODO finding |
| --- | --- | --- |
| Credo strict | W6-10 / #274; blocking `assert-credo-strict-baseline.py` in `control`. | Owning slice; no separate carry required by this bullet. |
| golangci-lint, Linux and Windows | Both advisory metrics in [CI](../../.github/workflows/ci.yml), no owning flip recorded. | **Carried:** “Comment-policy sweep: debt the deleted comments recorded” records **1,071** Linux issues ([`daemon-audit`](https://github.com/wxxb789/symmetry/actions/runs/46469369563/job/142026789768)) and **460** Windows issues ([`daemon-windows`](https://github.com/wxxb789/symmetry/actions/runs/46469369563/job/142026789889)). |
| Strict ESLint | The front-end lint command runs in the [contracts action](../../.github/actions/contracts-build/action.yml), without `continue-on-error`; a warning is not a zero-finding flip. | **Carried:** the comment-policy sweep section records **219 warnings, 0 errors** ([`contracts`](https://github.com/wxxb789/symmetry/actions/runs/46469369563/job/142026789819)). The 2 `@typescript-eslint/dot-notation` warnings in `vite.config.ts` are part of the total. |
| Ruff | Advisory step in [`legacy-route-audit`](https://github.com/wxxb789/symmetry/actions/runs/46469369563/job/142026738939) for the cited run; no owning flip recorded. | **Carried:** “scripts/ci ruff baseline: drop the #137 exclude and keep the gate's ruff version pinned” records **94 lint findings and 11 files to reformat** in CI, honoring the committed exclusions. The separate explicit-path cross-check at the same revision used Ruff 0.17.5 and recorded **12 lint findings and 67 format hunks across the 3 excluded files**. These are not part of the CI count. |
| ShellCheck / actionlint | Separate advisory steps in [`legacy-route-audit`](https://github.com/wxxb789/symmetry/actions/runs/46469369563/job/142026738939) for the cited run. | **Carried:** “Retro review follow-ups (second pass, 2026-11-20)” records **11 ShellCheck findings and 0 actionlint findings**. Actionlint ran with both ShellCheck and Pyflakes disabled; there is no shellcheck-enabled actionlint count in this evidence. |
| Changed-file jscpd | W6-11 / #268 defines the gate; W6-12b / #275 wires `jscpd-changed.py` in `contracts`. | Owning slices. |
| Coverage floors | W2-17 / #186 established advisory coverage; W6-10 / #274 put the Control floor in CI; W6-12 / #275 put the Go and frontend floors in CI. | Owning slices; see `coverage-control`, `coverage-daemon` and `coverage-frontend`. |
| Duration ratchets | W6-12 / #275 made the Go duration ratchet blocking; its [evidence record](rf-w6-12-wall-clock-ratchets-2026-11-24.md) distinguishes the Control baseline decision. | Owning slice. |

## Blocked, parked and dropped items

| Item | Program reason and condition | TODO carry finding |
| --- | --- | --- |
| W5-02 | D3: do not dispatch without both an owner-approved `harness.md` amendment covering OmO/OMP/generic/workspace Linux-owner policy and host prerequisites, and a green dispatched `linux-native-v2-acceptance` run for each kind's exact binary on a qualifying host. The goal's November 28 snapshot counted one cancelled and five failed dispatches; this record does not update that snapshot's run census. | **Present:** “Linux v2 owner hosts under the Ubuntu AppArmor userns restriction” names W5-02 and the amendment; “Linux v2 codex/claude containment case sets await their first dispatch” carries exact-binary per-kind evidence, with a dated status update. |
| W6-05 | D3: W5-02's amendment and green per-kind acceptance, then phase-1 landing and a recorded soak; the program makes the old W5-07 dependency moot because its live monitor stays. | **Present:** #336, “Refactor program: blocked and held carries,” names the amendment, exact-binary per-kind acceptance, phase-1 soak and the dropped W5-07 dependency. |
| W6-04 | D1 unfrozen by Q6=F2. Phase 0 re-anchored 2.4.1; Phase 1 merged behind the pinned Windows PE. Linux admission remains fail-closed until a dispatched `opencode_native_health` row is green; the frozen `shared` legs' F2 exclusion is re-anchored in the D3 amendment. | **Present:** “rf-acc-pi-durability-matrices: pi-evidence residual” records the exact row and the exclusion. |
| W6-06 | The goal's November 28 prose preserves HOLD for an owner re-scope (question 2): remove the W6-05 dependency and require R14 launcher diagnosis with a 06a/06b split. Its wave row records 06a merged and 06b not dispatched. The 06b contract and `refactor/owner-questions.md` (SHA-256 `c5783c05bb8ec6c5032008a93381952d828e1bb4dbeaca946b866cdddaced331`) record L4=a approving that split and dependency change. The remaining 06b condition in the contract is a green live `linux-native-v2-acceptance` run on a qualifying host for its ABI claims. | **Present:** #336, “Refactor program: blocked and held carries,” records 06a merged, 06b not dispatched, and owner confirmation for the re-scope and dependency removal as pending. The TODO carry does not repeat 06b's live oracle or resolve the differing owner-re-scope accounts. |
| W6-03 | Historical HOLD: re-draft after W4-12c supplies the Recorder handoff-capability query (O5; W4-12b precedes it). The wave row records #269 merged; the old HOLD is not an outstanding unblock condition. | No open carry required for this slice. The W5-01 residual mentioning W6-03 tracks a different consolidation. |
| W4-23 | Wave table says HOLD pending remeasurement after W4-12c and conductor approval. The measured contract records NO SLICE after remeasurement: one write funnel already exists and neither candidate passes R0. Reopen only on new current-head evidence of an invariant that would otherwise be duplicated. | No slice-specific carry found; the measured diagnosis is the disposition evidence, not an accepted implementation. |
| W5-07 | Dropped by W5-reconcile D: `endsMonitor()` already gives one terminal predicate at base and the re-scope would not compile within the owned set. No branch or reservation; the monitor remains the deferred live path. No unblock condition for the dropped slice. | No slice-specific carry found; the goal and dropped contract carry the disposition. |
| W5-13 | Dropped by W5-reconcile G: optional under D8, reviewers disputed whether there are genuine ST1005 cases; the contract records both measurements. No branch or config change; the exclusion stands. No unblock condition for the dropped slice. | The comment-policy sweep TODO carries the underlying ST1005 cleanup, not W5-13 as an open slice. |

The pending-refresh note in #336's TODO section still describes W6-13 as `not dispatched`;
#335 already corrected the authoritative wave row. The same note still accurately identifies
the W4-23 HOLD-versus-NO-SLICE question.

## Method and evidence limits

- Read the goal, TODO, workflow and the contracts action at the original snapshot. Checked named
  and indirect TODO carriers with:

  ```sh
  git grep -ni -E 'W4-23|W5-02|W5-07|W5-13|W6-03|W6-04|W6-05|W6-06|D3|golangci|eslint|ruff|shellcheck|actionlint|opencode_native_health|phase.1 soak|clone.bootstrap|launcher.*seam' origin/main -- docs/TODO.md
  ```

- At the refreshed `origin/main`, located #335 and #336 with the same `git log` lookup and
  compared both landed SHAs to GitHub. Read their changes directly with
  `git show 1fc6ce762a2e2cf2754596de10f31672dbcb8159 -- docs/goals/archive/0010-refactor-program.md`
  and `git show b85dabb4633a857e0c905a7bdfc4110eaec01c81 -- docs/TODO.md`. Cross-checked the
  cited CI counts with `gh run view 46469369563 -R wxxb789/symmetry --job <job-id> --log`.
- At original assembly, ran `git log --format='%H %s' --grep '#<PR>\b' origin/main -1` for each
  of the 112 original PR references,
  substituting the number for `<PR>`. In 14 cases a newer commit's message mentioned an older PR;
  resolved those with `git log --format='%H %s' --extended-regexp --grep '^([^[:cntrl:]]*\(#<PR>\)|Merge pull request #<PR> from .*)$' origin/main -1`.
  Compared each selected result to GitHub's `merge_commit_sha` and checked it against
  `git log --first-parent --format='%H' origin/main`. All 112 distinct PRs checked matched GitHub
  and the pinned first-parent history. Rechecked #329 on refreshed `origin/main` with the
  anchored lookup because #335 now mentions it. GitHub PR bodies were read separately for digest attribution.
- Measured exact bytes with `sha256sum` from the state root (`sha256sum contracts/<name>.md` for
  a contract and `sha256sum refactor/arch-decision-2-contracts.tsv` for the manifest). Also ran
  `sha256sum` on the cited state-root artifacts and on the reconstructed historical files outside
  the state root. Architecture snapshot candidates keep bytes before a later section and preserve
  one terminal LF when the candidate ends with blank lines; only exact digest matches are shown.
  For W6-13 the reconstruction applied each saved single-hunk patch byte-for-byte, checking every
  context line against the preserved dispatch copy. No state-root file was changed.

This record does not supply an owner verdict or re-execute any slice's acceptance. It does not
establish that a blocked item's unblock conditions are met, certify `docs/TODO.md` debt beyond
the named carries, or substitute present contract files or later reviews for missing historical
binding evidence. The goal and TODO files are unchanged by this record.
