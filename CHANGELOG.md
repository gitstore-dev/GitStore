# Changelog

## [0.1.0-alpha.14](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.13...v0.1.0-alpha.14) (2027-01-02)


### Features

* **api:** add automatic repair framework and ProductVariant by-key authority (WIP) ([#691](https://github.com/gitstore-dev/GitStore/issues/691)) ([f12aa59](https://github.com/gitstore-dev/GitStore/commit/f12aa59f496343c86d91607b362ef7b744ef3b08))
* **api:** add protected configuration inspection ([#742](https://github.com/gitstore-dev/GitStore/issues/742)) ([e3a58a1](https://github.com/gitstore-dev/GitStore/commit/e3a58a13f4f8fcff98ea3bb705458146f3c947d9))
* **api:** publish verified OIDC discovery profiles ([#741](https://github.com/gitstore-dev/GitStore/issues/741)) ([0dfe535](https://github.com/gitstore-dev/GitStore/commit/0dfe5359828b256245b06889f2e46222dcc35c88))
* **auth:** add self-access reviews ([#734](https://github.com/gitstore-dev/GitStore/issues/734)) ([66018f0](https://github.com/gitstore-dev/GitStore/commit/66018f0105a3adede84db81a410abb59b00acb26))
* **auth:** enable OPA RBAC writes and access reviews by default ([#658](https://github.com/gitstore-dev/GitStore/issues/658)) ([3776562](https://github.com/gitstore-dev/GitStore/commit/3776562a35bca3c1a79ae18570d5c55ec8150b92))
* **auth:** enable OPA startup and document standard groups ([#657](https://github.com/gitstore-dev/GitStore/issues/657)) ([682c9e0](https://github.com/gitstore-dev/GitStore/commit/682c9e0801ad0b8fa448399244be78e266923936))
* **auth:** simplify local actor bootstrap and enforce opaque IDs ([#740](https://github.com/gitstore-dev/GitStore/issues/740)) ([4734140](https://github.com/gitstore-dev/GitStore/commit/4734140cd99d7fb2a17e328acacb8aa24d71327a))
* **capacity:** add Collection lifecycle membership-storage evidence profile ([#712](https://github.com/gitstore-dev/GitStore/issues/712)) ([f23e1fe](https://github.com/gitstore-dev/GitStore/commit/f23e1fedbbee14c03184726dbd95ebbcc7094ccf))
* **collection:** add Collection.products membership connection ([#724](https://github.com/gitstore-dev/GitStore/issues/724)) ([3c6f4c0](https://github.com/gitstore-dev/GitStore/commit/3c6f4c05315bd643b86da286560cf7da5e7f19c5))
* **collection:** add controller status write and membership evaluation contract ([#710](https://github.com/gitstore-dev/GitStore/issues/710)) ([a2c9384](https://github.com/gitstore-dev/GitStore/commit/a2c9384445b203f7bc9837ee1252dc4f65e66572))
* **collection:** add evaluation-pinned membership pages and cursors ([#723](https://github.com/gitstore-dev/GitStore/issues/723)) ([1df0077](https://github.com/gitstore-dev/GitStore/commit/1df0077076bbc5fa2b8d32204eb922c056311dab))
* **collection:** add foreground Collection deletion ([#726](https://github.com/gitstore-dev/GitStore/issues/726)) ([0701055](https://github.com/gitstore-dev/GitStore/commit/0701055d56eb09754846ea8fee86dd1e107b9264))
* **collection:** add Git-backed createCollection and updateCollection ([#707](https://github.com/gitstore-dev/GitStore/issues/707)) ([370c407](https://github.com/gitstore-dev/GitStore/commit/370c407f04b58667ff1b3056f42de5ea7d91a906))
* **collection:** add status-only datastore write for updateCollectionStatus ([#714](https://github.com/gitstore-dev/GitStore/issues/714)) ([2bc449e](https://github.com/gitstore-dev/GitStore/commit/2bc449efa81cbfe523d369e711e7801ec043ebdb))
* **collection:** add the bucketed versioned membership table and datastore ([#719](https://github.com/gitstore-dev/GitStore/issues/719)) ([88d5b53](https://github.com/gitstore-dev/GitStore/commit/88d5b5342a5514a8ae0c8ba5c1648c64a4e77017))
* **collection:** add the controller-only membership apply mutation ([#720](https://github.com/gitstore-dev/GitStore/issues/720)) ([52afab9](https://github.com/gitstore-dev/GitStore/commit/52afab9393ecae7f5862b51420fba7645627d051))
* **collection:** define Collection targetRef as a Product resource type ([#706](https://github.com/gitstore-dev/GitStore/issues/706)) ([8200eee](https://github.com/gitstore-dev/GitStore/commit/8200eee7ec86417da95501c96ce8b80fdfa17718))
* **collection:** drop membership rows when a Collection is deleted ([#721](https://github.com/gitstore-dev/GitStore/issues/721)) ([75b0881](https://github.com/gitstore-dev/GitStore/commit/75b088185eb77d9244f2d202ae8a3cf33d8bc116))
* **collection:** reconcile and converge Collection membership ([#729](https://github.com/gitstore-dev/GitStore/issues/729)) ([54eccc0](https://github.com/gitstore-dev/GitStore/commit/54eccc01050a5e8a06bddd2e4b549a470e426c5a))
* **collection:** reconcile Collection membership into status ([#711](https://github.com/gitstore-dev/GitStore/issues/711)) ([d874854](https://github.com/gitstore-dev/GitStore/commit/d874854b0fc5551dd22c3f094450f14edf2fba0c))
* **collection:** roll back abandoned membership attempts in applyCollectionMembership ([#727](https://github.com/gitstore-dev/GitStore/issues/727)) ([cad963b](https://github.com/gitstore-dev/GitStore/commit/cad963bec3c85596073233853151945ef3884c89))
* **controller:** observe Product labels in the typed Product list/watch ([#709](https://github.com/gitstore-dev/GitStore/issues/709)) ([50ff8f3](https://github.com/gitstore-dev/GitStore/commit/50ff8f38d4fb3ac4f87a63a799c84a826e0aca87))
* **datastore:** add shared owner-reference attachment/removal fence ([#725](https://github.com/gitstore-dev/GitStore/issues/725)) ([1fd10cf](https://github.com/gitstore-dev/GitStore/commit/1fd10cf994acf0c4b81e69e6e2441a5c8e284911))
* **discovery:** bound metadata recovery and capability publication ([#752](https://github.com/gitstore-dev/GitStore/issues/752)) ([e75f1ce](https://github.com/gitstore-dev/GitStore/commit/e75f1ced2b46029f6a3b615f0c96141797c34ed2))
* **discovery:** publish runtime capabilities ([#736](https://github.com/gitstore-dev/GitStore/issues/736)) ([2e410d3](https://github.com/gitstore-dev/GitStore/commit/2e410d312e87af9964e1eb81bad79c08d285c5b6))


### Bug Fixes

* **api:** admit a Translation whose target is created in the same push ([#651](https://github.com/gitstore-dev/GitStore/issues/651)) ([9d77579](https://github.com/gitstore-dev/GitStore/commit/9d77579425d130d75eb3d3136e19ec412144ca2b))
* **api:** automatically recover category ancestor index ([#659](https://github.com/gitstore-dev/GitStore/issues/659)) ([7141128](https://github.com/gitstore-dev/GitStore/commit/71411280d91bbf422d558f16d2f5cdaa927af08d))
* **api:** automatically recover category product membership ([#660](https://github.com/gitstore-dev/GitStore/issues/660)) ([14b8e43](https://github.com/gitstore-dev/GitStore/commit/14b8e438ecc6e1c7aa146a92d1ba6a44b59b3bf1))
* **api:** automatically restore ServiceAccount listings ([#656](https://github.com/gitstore-dev/GitStore/issues/656)) ([ed288cf](https://github.com/gitstore-dev/GitStore/commit/ed288cf4fdb08163f657460e7188d721dc893447))
* **api:** converge ProductVariant create and fence contention ([#699](https://github.com/gitstore-dev/GitStore/issues/699)) ([#700](https://github.com/gitstore-dev/GitStore/issues/700)) ([40b5d20](https://github.com/gitstore-dev/GitStore/commit/40b5d20e504713601ca99b38a6dfb73138f92680))
* **api:** converge ProductVariant create under concurrent parent status writes ([#703](https://github.com/gitstore-dev/GitStore/issues/703)) ([6614814](https://github.com/gitstore-dev/GitStore/commit/66148140d5ef16e14c9d94ecc226f0b206c3f85b)), closes [#699](https://github.com/gitstore-dev/GitStore/issues/699)
* **api:** fingerprint pricing dependency behaviour, not versions ([#748](https://github.com/gitstore-dev/GitStore/issues/748)) ([782b596](https://github.com/gitstore-dev/GitStore/commit/782b596b20624b9570fdd978a4f87125364ffcdd))
* **api:** include Git transport in diagnostics readiness ([#735](https://github.com/gitstore-dev/GitStore/issues/735)) ([ad81c7d](https://github.com/gitstore-dev/GitStore/commit/ad81c7dc14decc435d8d65435cfd211574ae598e))
* **api:** log expected datastore conflicts at debug ([#701](https://github.com/gitstore-dev/GitStore/issues/701)) ([d9128cf](https://github.com/gitstore-dev/GitStore/commit/d9128cf8bfd405d4eea0bb5b7c483da5bf8ecedb)), closes [#699](https://github.com/gitstore-dev/GitStore/issues/699)
* **api:** recover category taxonomy locators ([#662](https://github.com/gitstore-dev/GitStore/issues/662)) ([558b195](https://github.com/gitstore-dev/GitStore/commit/558b195763011f01650552bb1f43fc71c172e66e))
* **api:** reject selection changes on bound ProductVariants ([#704](https://github.com/gitstore-dev/GitStore/issues/704)) ([0c8e607](https://github.com/gitstore-dev/GitStore/commit/0c8e60743deaa9a5e8b8e958069d191dcf2574fe))
* **api:** require explicit OIDC resource audience ([#749](https://github.com/gitstore-dev/GitStore/issues/749)) ([6aa5ccb](https://github.com/gitstore-dev/GitStore/commit/6aa5ccb7a6966b4052fc89fe513fbe90a94b94a9))
* **auth:** publish memdb source frontiers for OPA startup ([#661](https://github.com/gitstore-dev/GitStore/issues/661)) ([a23c107](https://github.com/gitstore-dev/GitStore/commit/a23c1073237d78551d685c819280d14389d52f01))
* **collection-lifecycle:** grant the controller collection status write ([#716](https://github.com/gitstore-dev/GitStore/issues/716)) ([322742a](https://github.com/gitstore-dev/GitStore/commit/322742a7d01a7154b1b6e4c5857c3e7dcb1194b1))
* **collection:** keep Relay IDs opaque to the controller; decode them in applyCollectionMembership ([#732](https://github.com/gitstore-dev/GitStore/issues/732)) ([faeef98](https://github.com/gitstore-dev/GitStore/commit/faeef98b7f87540615cd913c6091d913a8067bb4))
* correct rolling-upgrade baseline and cover discovery selectors ([#755](https://github.com/gitstore-dev/GitStore/issues/755)) ([14ca74c](https://github.com/gitstore-dev/GitStore/commit/14ca74cba60a4aa44e82dd1f502eb0e0e6deb751))
* **rbac:** keep Namespace Relay IDs opaque to the controller's owner access ([#733](https://github.com/gitstore-dev/GitStore/issues/733)) ([6698914](https://github.com/gitstore-dev/GitStore/commit/6698914cf7f017a41e7f8afa0220be9a33c16586))
* rebaseline checkpoint storage ([#672](https://github.com/gitstore-dev/GitStore/issues/672)) ([edefe16](https://github.com/gitstore-dev/GitStore/commit/edefe160a8ed57deaf30ae631cd5db2440abdfdf))
* rebaseline Scylla migration history ([#673](https://github.com/gitstore-dev/GitStore/issues/673)) ([e8a0f70](https://github.com/gitstore-dev/GitStore/commit/e8a0f7059a344cd32d6b8b885d58909cfa619fa4))
* **scylla:** cut watch convergence latency and stabilize Scylla CI ([#747](https://github.com/gitstore-dev/GitStore/issues/747)) ([de6114c](https://github.com/gitstore-dev/GitStore/commit/de6114c7bb4a03c31cb3136a91b3db5b007ea5ff))
* **scylla:** prevent namespace fence recovery stalls ([#715](https://github.com/gitstore-dev/GitStore/issues/715)) ([38f6d62](https://github.com/gitstore-dev/GitStore/commit/38f6d62b43309dba58bd797724cc3cf2123a0883))


### Documentation

* **adr:** tie the by-name existence disclosure to the [@authorize](https://github.com/authorize) migration ([#649](https://github.com/gitstore-dev/GitStore/issues/649)) ([2a8b6c1](https://github.com/gitstore-dev/GitStore/commit/2a8b6c11bdc8a0edc5d26499b04101dc8b20f54e))
* align contributor guidance with alpha policy ([#671](https://github.com/gitstore-dev/GitStore/issues/671)) ([b7ff1be](https://github.com/gitstore-dev/GitStore/commit/b7ff1bea6658f742f8553b381232cb316ba6b4ae))
* **collection:** document the Collection lifecycle and reconcile ADR 0007 ([#730](https://github.com/gitstore-dev/GitStore/issues/730)) ([56e9c40](https://github.com/gitstore-dev/GitStore/commit/56e9c40525a2a3eef314c60e09f600d068a01c42))
* **development:** move local Docker troubleshooting guide ([#664](https://github.com/gitstore-dev/GitStore/issues/664)) ([092c63b](https://github.com/gitstore-dev/GitStore/commit/092c63b7050a923a9ddb759555c470d8b4a8be5d))
* number publication lifecycle guide ([#670](https://github.com/gitstore-dev/GitStore/issues/670)) ([4a95f44](https://github.com/gitstore-dev/GitStore/commit/4a95f44c640a90f810c7713e5ca3e3538ab1b08b))
* reconcile capabilities discovery checklist ([#739](https://github.com/gitstore-dev/GitStore/issues/739)) ([bdafa42](https://github.com/gitstore-dev/GitStore/commit/bdafa42da6ad61da13fa29b4e2b99a1d6005a986))
* reorganize design documentation ([#750](https://github.com/gitstore-dev/GitStore/issues/750)) ([208b84a](https://github.com/gitstore-dev/GitStore/commit/208b84ae69d8abbb134f4d11625247927474567d))
* **runbooks:** lead troubleshooting with commands ([#663](https://github.com/gitstore-dev/GitStore/issues/663)) ([8da3063](https://github.com/gitstore-dev/GitStore/commit/8da30630807b4036840238bc8794fc6199f88f29))
* separate operator runbooks from reference guides ([#669](https://github.com/gitstore-dev/GitStore/issues/669)) ([444049e](https://github.com/gitstore-dev/GitStore/commit/444049e81fe2a832a6e43afd9cd8e36fb5bf53c7))
* simplify alpha planning policy ([#667](https://github.com/gitstore-dev/GitStore/issues/667)) ([8259444](https://github.com/gitstore-dev/GitStore/commit/8259444d8187c742b4c71ce987a3811e489f8407))
* **spec:** mark T104 retained-state recovery fixtures done ([#654](https://github.com/gitstore-dev/GitStore/issues/654)) ([404077b](https://github.com/gitstore-dev/GitStore/commit/404077b5983439eef6be6998a2d6d9bb9d615727))
* **spec:** plan Collection lifecycle (068) and define delivery slices ([#484](https://github.com/gitstore-dev/GitStore/issues/484)) ([b388643](https://github.com/gitstore-dev/GitStore/commit/b3886431deeed58ba1648a6319550fcdf570d69f))
* **spec:** record 067 task status for T090, T095, T098, T104, T105 and T115 ([#653](https://github.com/gitstore-dev/GitStore/issues/653)) ([2680543](https://github.com/gitstore-dev/GitStore/commit/2680543c631dc5255180062de9a0047151ddca90))
* **spec:** record Collection membership storage evidence (T024) ([#717](https://github.com/gitstore-dev/GitStore/issues/717)) ([ddcdc85](https://github.com/gitstore-dev/GitStore/commit/ddcdc857890c3f5a52fc84f3fe98c8bf87db5ff9))
* **spec:** select the controller-owned membership table (T025) ([#718](https://github.com/gitstore-dev/GitStore/issues/718)) ([b24ca79](https://github.com/gitstore-dev/GitStore/commit/b24ca794d0a18dc3151722498e1273674315c619))
* **specs:** plan deployment discovery and self-access reviews ([#592](https://github.com/gitstore-dev/GitStore/issues/592)) ([106ed23](https://github.com/gitstore-dev/GitStore/commit/106ed2377a43cbed93596c597809f37e3e9eb7bd))
* **spec:** update Status for specs 067 and 071 ([#655](https://github.com/gitstore-dev/GitStore/issues/655)) ([4c3afd0](https://github.com/gitstore-dev/GitStore/commit/4c3afd07a8a389f2d56b0720fde7574d15840914))

## [0.1.0-alpha.13](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.12...v0.1.0-alpha.13) (2026-12-04)


### Features

* **admission:** add report discovery and journal watches ([#634](https://github.com/gitstore-dev/GitStore/issues/634)) ([b7ef3c2](https://github.com/gitstore-dev/GitStore/commit/b7ef3c25ee0d7bd39f995c8d2b94a53a995e0d9d))
* **admission:** expose bounded single-report SARIF reads ([#631](https://github.com/gitstore-dev/GitStore/issues/631)) ([c17e66b](https://github.com/gitstore-dev/GitStore/commit/c17e66b86676e75f5e6ca2495bf98eec6e789156))
* **admission:** preserve validated diagnostic source regions ([#628](https://github.com/gitstore-dev/GitStore/issues/628)) ([3d7ff9c](https://github.com/gitstore-dev/GitStore/commit/3d7ff9cf3a2dd628e49fbeaf84e4798899a32879))
* **admission:** retain terminal diagnostic snapshots ([#627](https://github.com/gitstore-dev/GitStore/issues/627)) ([cec37cf](https://github.com/gitstore-dev/GitStore/commit/cec37cf8a604b1c3eed9f801ce734778cbb3dad2))
* **api:** add admission report storage and authorized reads ([#620](https://github.com/gitstore-dev/GitStore/issues/620)) ([4c180bf](https://github.com/gitstore-dev/GitStore/commit/4c180bf1ff031f46b03fb11cd7a8dfc5ac2b9604))
* **catalog:** implement ProductVariant full lifecycle ([#482](https://github.com/gitstore-dev/GitStore/issues/482)) ([4b3aa1a](https://github.com/gitstore-dev/GitStore/commit/4b3aa1a662dd8546a53c6a71d6ad93bb1310d1fb))
* **translation:** remove the Translation feature gate ([#630](https://github.com/gitstore-dev/GitStore/issues/630)) ([71584b7](https://github.com/gitstore-dev/GitStore/commit/71584b7bd0b0e269fc229e73038fd907ab095226))


### Bug Fixes

* **api:** raise the default Admin request and complexity budgets ([#629](https://github.com/gitstore-dev/GitStore/issues/629)) ([eb8395a](https://github.com/gitstore-dev/GitStore/commit/eb8395af29206ff2fe5286232e36eedf956f0c5c))
* **config:** match the shipped Admin IP rate limit to the raised defaults ([#632](https://github.com/gitstore-dev/GitStore/issues/632)) ([86c59ec](https://github.com/gitstore-dev/GitStore/commit/86c59ecbb22871ffccb3de25482b5506977b4e72))
* **controller:** keep a per-target translation read error from pausing every kind ([#635](https://github.com/gitstore-dev/GitStore/issues/635)) ([ed9c4db](https://github.com/gitstore-dev/GitStore/commit/ed9c4dbb1b89d0ca1a36f4ea7b1439f286bda6f1))


### Documentation

* consolidate translation guidance into existing guides ([#621](https://github.com/gitstore-dev/GitStore/issues/621)) ([711d2df](https://github.com/gitstore-dev/GitStore/commit/711d2dfb775f2b290631121fc353736b90d4186b))

## [0.1.0-alpha.12](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.11...v0.1.0-alpha.12) (2026-11-25)


### Features

* **auth:** add portable API and controller bootstrap commands ([#615](https://github.com/gitstore-dev/GitStore/issues/615)) ([04daf61](https://github.com/gitstore-dev/GitStore/commit/04daf613160029d3e95897358f740760581105dd))


### Bug Fixes

* **git:** resolve quarantine reference delta bases ([#612](https://github.com/gitstore-dev/GitStore/issues/612)) ([f24f583](https://github.com/gitstore-dev/GitStore/commit/f24f583932419af2de0e079376d70457c9f6d5c8))

## [0.1.0-alpha.11](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.10...v0.1.0-alpha.11) (2026-11-25)


### ⚠ BREAKING CHANGES

* **auth:** use api.auth.static_users.jwt and GITSTORE_API__AUTH__STATIC_USERS__JWT__*; the old session-token setting path has no compatibility alias.
* **graphql:** ServiceAccount create, rotate, delete and token issuance reject previously ignored unsupported apiVersion/kind values. Use authentication.gitstore.dev/v1beta1 and the appropriate kind, or omit the GraphQL fields to use defaults. Update explicit clients before deploying the server validation.

### Features

* **admission:** infer omitted namespaces from repository scope ([#610](https://github.com/gitstore-dev/GitStore/issues/610)) ([e95ac03](https://github.com/gitstore-dev/GitStore/commit/e95ac03183cb3c4e78bdfbe4bb3f431bf6f4e961))
* **api:** compose runtime roles and advertised endpoints ([#581](https://github.com/gitstore-dev/GitStore/issues/581)) ([41975b4](https://github.com/gitstore-dev/GitStore/commit/41975b4483066d2543306e7b84bb91fa27858e2a))
* **authz:** add opt-in Git-backed RBAC and embedded OPA ([#455](https://github.com/gitstore-dev/GitStore/issues/455)) ([3da5101](https://github.com/gitstore-dev/GitStore/commit/3da5101acc13937d47df2f9e6b9bf6fa376ae40c))
* **grpc:** add bounded canonical ref and manifest proofs ([#597](https://github.com/gitstore-dev/GitStore/issues/597)) ([d7e39d7](https://github.com/gitstore-dev/GitStore/commit/d7e39d7d77ae5b4b77d264dfcd0fc7186d47913a))
* **i18n:** implement Git-authored Translation contract ([#604](https://github.com/gitstore-dev/GitStore/issues/604)) ([86b1c15](https://github.com/gitstore-dev/GitStore/commit/86b1c15ea283750bd7e572c044f975b035dbbad8))


### Bug Fixes

* **api:** normalize frontmatter enum boundaries ([#549](https://github.com/gitstore-dev/GitStore/issues/549)) ([260e73e](https://github.com/gitstore-dev/GitStore/commit/260e73e896af421dbb44d45e9d89e45e2acf2982))
* **auth:** match USER namespace policy to authenticated subject ([#553](https://github.com/gitstore-dev/GitStore/issues/553)) ([1d9eb26](https://github.com/gitstore-dev/GitStore/commit/1d9eb26326be661e2b1ecbce3249bd2c59463053))
* **auth:** refresh expired directory lookup leases once ([#588](https://github.com/gitstore-dev/GitStore/issues/588)) ([ca8c9dd](https://github.com/gitstore-dev/GitStore/commit/ca8c9ddcab4fc8cd252ca546742dbabf00a10ade))
* **authz:** preserve bounded policy during tier replacement ([#575](https://github.com/gitstore-dev/GitStore/issues/575)) ([6e54852](https://github.com/gitstore-dev/GitStore/commit/6e5485244b22a41a118ee7ef070a71465fc55853))
* **authz:** preserve canonical namespace creation denial codes ([#568](https://github.com/gitstore-dev/GitStore/issues/568)) ([dbddf82](https://github.com/gitstore-dev/GitStore/commit/dbddf82c0ed5fd4ec425db0a80646081ef0439c9))
* **capacity:** preserve independent tier admission clocks ([#577](https://github.com/gitstore-dev/GitStore/issues/577)) ([1c2ec2c](https://github.com/gitstore-dev/GitStore/commit/1c2ec2c06c3e5d65eacb3049252a9a86e9529999))
* **cdc:** advance quiet streams after completed query windows ([#555](https://github.com/gitstore-dev/GitStore/issues/555)) ([777813b](https://github.com/gitstore-dev/GitStore/commit/777813bdbb2773e4788c14b690249ec30ba0bde8))
* **config:** remove alpha legacy configuration mappings ([#552](https://github.com/gitstore-dev/GitStore/issues/552)) ([dca7cb2](https://github.com/gitstore-dev/GitStore/commit/dca7cb2b0658df942d13c7b94cb4bc45c8a48f0c))
* **controller:** defer API outages without poisoning pending work ([#551](https://github.com/gitstore-dev/GitStore/issues/551)) ([9aeea3a](https://github.com/gitstore-dev/GitStore/commit/9aeea3a97c8ad3fbbd33f2eda6414fa020760a6d))
* **controller:** notify bindings of role lifecycle changes ([#590](https://github.com/gitstore-dev/GitStore/issues/590)) ([408e514](https://github.com/gitstore-dev/GitStore/commit/408e5141506fa697410dc162095864eeb2ee50d3))
* **controller:** treat empty checkpoint fanout as idle ([#554](https://github.com/gitstore-dev/GitStore/issues/554)) ([5d71e9b](https://github.com/gitstore-dev/GitStore/commit/5d71e9b05267f8371e8370f5a4639bd175bef9e2))
* **graphql:** align identity resource input conventions ([#586](https://github.com/gitstore-dev/GitStore/issues/586)) ([0b8b505](https://github.com/gitstore-dev/GitStore/commit/0b8b505a7d91cea9be7d1495cdccef88fd5742ec)), closes [#548](https://github.com/gitstore-dev/GitStore/issues/548)
* **graphql:** return access reviews without mutation payloads ([#589](https://github.com/gitstore-dev/GitStore/issues/589)) ([de194eb](https://github.com/gitstore-dev/GitStore/commit/de194eb1ca247ab3ba8ec7e51363bbc37bb63655))
* **grpc:** return actual blob sizes in ListFiles ([#587](https://github.com/gitstore-dev/GitStore/issues/587)) ([8ee905d](https://github.com/gitstore-dev/GitStore/commit/8ee905d0815b097a5b846e36121041d9ae9ee77a)), closes [#125](https://github.com/gitstore-dev/GitStore/issues/125)
* install clone-shared hooks safely from worktrees ([#565](https://github.com/gitstore-dev/GitStore/issues/565)) ([f5912bc](https://github.com/gitstore-dev/GitStore/commit/f5912bcbe1e5917776cf0103a65472437fb0a0b8))
* **rbac:** expose exact applied revision observations ([#595](https://github.com/gitstore-dev/GitStore/issues/595)) ([bb87651](https://github.com/gitstore-dev/GitStore/commit/bb87651c2a0ce02c5fa91bd2e166d60d41a2c0b6))
* **rbac:** fence bounded source publication and recovery ([#598](https://github.com/gitstore-dev/GitStore/issues/598)) ([9697908](https://github.com/gitstore-dev/GitStore/commit/9697908f345609de17fa863dbcc56924a4282fbd))
* **rbac:** preserve origin-check worker capacity ([#578](https://github.com/gitstore-dev/GitStore/issues/578)) ([0df76b9](https://github.com/gitstore-dev/GitStore/commit/0df76b9c93566c939c0c4d4d53e00db51fea5c7d))
* **rbac:** recover cold namespace captures and prove native faults ([#594](https://github.com/gitstore-dev/GitStore/issues/594)) ([694fa24](https://github.com/gitstore-dev/GitStore/commit/694fa2408ff1a835d524a51386d07381c91f5439))
* **test:** tolerate incomplete live RBAC source tails ([#591](https://github.com/gitstore-dev/GitStore/issues/591)) ([32b9e1c](https://github.com/gitstore-dev/GitStore/commit/32b9e1cc0cfba3d5ce24dcd4b4e8769c540d06a4))
* use selected Go toolchains for formatting checks ([#567](https://github.com/gitstore-dev/GitStore/issues/567)) ([a2a0b4d](https://github.com/gitstore-dev/GitStore/commit/a2a0b4db42139dcf720ee78c9565a10ae026d1b4))


### Performance Improvements

* **authz:** share translated rules across action indexes ([#570](https://github.com/gitstore-dev/GitStore/issues/570)) ([cbc21ad](https://github.com/gitstore-dev/GitStore/commit/cbc21ade1de2b88c1806cf6f99e8e93efe3fb6fa))


### Documentation

* align maintained guides with current runtime ([#556](https://github.com/gitstore-dev/GitStore/issues/556)) ([3d1e011](https://github.com/gitstore-dev/GitStore/commit/3d1e011a10f11d90f79be3502c8a27be6dcf5de0))
* **rbac:** separate correctness closure from production capacity ([#593](https://github.com/gitstore-dev/GitStore/issues/593)) ([650beab](https://github.com/gitstore-dev/GitStore/commit/650beab4d24434a8dae9ddc5347694ad1e4c8e1b))
* scope replica safety to production profiles and providers ([#611](https://github.com/gitstore-dev/GitStore/issues/611)) ([97403bd](https://github.com/gitstore-dev/GitStore/commit/97403bde6345a364c1cb5d5e76a312ec58b91dfc))


### Code Refactoring

* **auth:** scope session JWT configuration to static users ([#596](https://github.com/gitstore-dev/GitStore/issues/596)) ([57459dc](https://github.com/gitstore-dev/GitStore/commit/57459dc5fe60786c3b5693b47264d1e58aefa13b))

## [0.1.0-alpha.10](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.9...v0.1.0-alpha.10) (2026-11-09)


### ⚠ BREAKING CHANGES

* **observability:** record metrics through OpenTelemetry SDKs ([#543](https://github.com/gitstore-dev/GitStore/issues/543))

### Features

* **auth:** implement Kratos user directory and actor administration ([#454](https://github.com/gitstore-dev/GitStore/issues/454)) ([010a4bc](https://github.com/gitstore-dev/GitStore/commit/010a4bcd5c120f8886515cbc8a98fa54166e1a8c))
* **ownership:** complete resource owner-reference lifecycle ([#379](https://github.com/gitstore-dev/GitStore/issues/379)) ([845c8eb](https://github.com/gitstore-dev/GitStore/commit/845c8ebb93bd8c6e5b0d260ce27a9f1e977df256))


### Bug Fixes

* **admission:** finish endpoint-split push convergence acceptance ([#535](https://github.com/gitstore-dev/GitStore/issues/535)) ([fad8bbb](https://github.com/gitstore-dev/GitStore/commit/fad8bbba7ca219217d504dd807a2786d5a49156a))
* **capacity:** require controller readiness in managed runs ([#541](https://github.com/gitstore-dev/GitStore/issues/541)) ([52791c9](https://github.com/gitstore-dev/GitStore/commit/52791c9444162c073ea67b92759dc757806939a3))
* salvage Git negotiation and capacity metric correctness ([#544](https://github.com/gitstore-dev/GitStore/issues/544)) ([b5c3f97](https://github.com/gitstore-dev/GitStore/commit/b5c3f97471961c1e9c066f883d18eedea197113b))
* **scylla:** paginate owner dependents by kind ([#546](https://github.com/gitstore-dev/GitStore/issues/546)) ([e9cbe2d](https://github.com/gitstore-dev/GitStore/commit/e9cbe2d7b22d9ca62be52bde64f20fa891a625a3))


### Documentation

* **spec:** correct Status for specs 050 and 070 ([#539](https://github.com/gitstore-dev/GitStore/issues/539)) ([4551c9d](https://github.com/gitstore-dev/GitStore/commit/4551c9d4d2f1a2aee71f2f7449f260e0b4c22723))


### Code Refactoring

* **observability:** record metrics through OpenTelemetry SDKs ([#543](https://github.com/gitstore-dev/GitStore/issues/543)) ([1022add](https://github.com/gitstore-dev/GitStore/commit/1022add004df8586ee63c6cef5480d4ad3d11417))

## [0.1.0-alpha.9](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.8...v0.1.0-alpha.9) (2026-11-05)


### ⚠ BREAKING CHANGES

* **api:** replace /graphql and api.port with /admin/graphql on api.admin_port and /storefront/graphql on api.storefront_port; upgrade API clients and routing together.
* **scylla:** partition Products and isolate namespace catalog fences ([#527](https://github.com/gitstore-dev/GitStore/issues/527))
* **api:** File reads now use file(by: FileBy!); the flat namespace/name query arguments are removed.

### Features

* **api:** split Admin and Storefront GraphQL endpoints ([#531](https://github.com/gitstore-dev/GitStore/issues/531)) ([be97e94](https://github.com/gitstore-dev/GitStore/commit/be97e94223b8151b158c043260ced4fca75eea4f))
* **api:** unify resource metadata with scope-aware namespace validation ([#521](https://github.com/gitstore-dev/GitStore/issues/521)) ([4751d4e](https://github.com/gitstore-dev/GitStore/commit/4751d4e842851aac0b05aa6fdb68b594207dcae3))
* **auth:** bound authorization decision diagnostics ([#536](https://github.com/gitstore-dev/GitStore/issues/536)) ([21984ed](https://github.com/gitstore-dev/GitStore/commit/21984ed9d011a4839c1aaa8fc5e9ce6c65bf0e63))
* **auth:** expose bounded registry reload diagnostics ([#537](https://github.com/gitstore-dev/GitStore/issues/537)) ([824bb96](https://github.com/gitstore-dev/GitStore/commit/824bb96b9321ae04caba464863f7fe1b5d27ecec))
* **controller:** record consumed resource snapshots ([#533](https://github.com/gitstore-dev/GitStore/issues/533)) ([52498f3](https://github.com/gitstore-dev/GitStore/commit/52498f33cbd2687f6b8226bc5139c1152fa0b19e))


### Bug Fixes

* **api:** align File lookups with resource selectors ([#523](https://github.com/gitstore-dev/GitStore/issues/523)) ([50f2da6](https://github.com/gitstore-dev/GitStore/commit/50f2da6c3f1f1702d9baa543be7c8d6c91b0d1ca))
* **controller:** bind repository storage verification to UID ([#530](https://github.com/gitstore-dev/GitStore/issues/530)) ([3f08b65](https://github.com/gitstore-dev/GitStore/commit/3f08b656cf414d592a1be29e47cc829b286b3655))
* **controller:** preserve authored catalog revisions ([#534](https://github.com/gitstore-dev/GitStore/issues/534)) ([7e934fd](https://github.com/gitstore-dev/GitStore/commit/7e934fd882d8b420692eb79664f650d0e6de907d))
* **controller:** preserve category work across status conflicts ([#529](https://github.com/gitstore-dev/GitStore/issues/529)) ([4648798](https://github.com/gitstore-dev/GitStore/commit/4648798eea4a4cfca21e8db7fbc9a903deef627a))
* **scylla:** partition Products and isolate namespace catalog fences ([#527](https://github.com/gitstore-dev/GitStore/issues/527)) ([e84c66c](https://github.com/gitstore-dev/GitStore/commit/e84c66cb697cd63c554f5750d54ce0befa13205f))


### Documentation

* clarify resource storage groups and operational guidance ([#528](https://github.com/gitstore-dev/GitStore/issues/528)) ([b7645d9](https://github.com/gitstore-dev/GitStore/commit/b7645d99d1c31c7821b36f5bcd0689ad17a8a374))

## [0.1.0-alpha.8](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.7...v0.1.0-alpha.8) (2026-11-03)


### ⚠ BREAKING CHANGES

* **file:** select storage with spec.provider ([#515](https://github.com/gitstore-dev/GitStore/issues/515))
* **api:** Missing typed and Node resources return null with NOT_FOUND diagnostics instead of silent absence. Invalid batch IDs return indexed BAD_USER_INPUT errors while retaining other authorized results.

### Features

* **infra:** add DigitalOcean infrastructure provisioning ([#514](https://github.com/gitstore-dev/GitStore/issues/514)) ([5be0f8b](https://github.com/gitstore-dev/GitStore/commit/5be0f8bb4e930ac07ef0b4d40b44edb638bef1d2))
* **observability:** extract private bounded Go profiling ([#513](https://github.com/gitstore-dev/GitStore/issues/513)) ([d5da686](https://github.com/gitstore-dev/GitStore/commit/d5da6860a4141d94598b6f98db58438e212e429a))
* **observability:** route core signals through the collector ([#511](https://github.com/gitstore-dev/GitStore/issues/511)) ([5369cca](https://github.com/gitstore-dev/GitStore/commit/5369ccaab8fd0c126392fb730e5bad02614d26db))


### Bug Fixes

* **api:** unify GraphQL resource lookup error envelopes ([#510](https://github.com/gitstore-dev/GitStore/issues/510)) ([85f5994](https://github.com/gitstore-dev/GitStore/commit/85f599405aa1a5bae736716d132fc6ca1a788d49))
* **makefile:** separate controller signing generation and enrollment ([#517](https://github.com/gitstore-dev/GitStore/issues/517)) ([07ec053](https://github.com/gitstore-dev/GitStore/commit/07ec0530c9d260694c222506bf3be26c5ef45bc7))


### Documentation

* **architecture:** define app capabilities and installation contracts ([#507](https://github.com/gitstore-dev/GitStore/issues/507)) ([8ee50fd](https://github.com/gitstore-dev/GitStore/commit/8ee50fdf7b2efbe6001862fee1c2bafd44d0e5f9))
* **auth:** align workload assertions with reference OIDC and UserDir ([#508](https://github.com/gitstore-dev/GitStore/issues/508)) ([99a9d3a](https://github.com/gitstore-dev/GitStore/commit/99a9d3a32eb1f590e1d24ac68a3d3e59df93b6b5))
* **authorization:** explain local RBAC policies and examples ([#518](https://github.com/gitstore-dev/GitStore/issues/518)) ([dafde0a](https://github.com/gitstore-dev/GitStore/commit/dafde0a16182aa94671b7a3237973f5206410c16))
* restore GitStore branding assets and README banner ([#520](https://github.com/gitstore-dev/GitStore/issues/520)) ([242a769](https://github.com/gitstore-dev/GitStore/commit/242a76955799b97ecbb096b86f114deb7e91ece5))
* scope contributor instructions and general guardrails ([#519](https://github.com/gitstore-dev/GitStore/issues/519)) ([5ee783d](https://github.com/gitstore-dev/GitStore/commit/5ee783d539b82065286cbc448b6ededb9fc3e595))


### Code Refactoring

* **file:** select storage with spec.provider ([#515](https://github.com/gitstore-dev/GitStore/issues/515)) ([0065b76](https://github.com/gitstore-dev/GitStore/commit/0065b76c9d49fcfb0f66ac90b022558cf1164496))

## [0.1.0-alpha.7](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.6...v0.1.0-alpha.7) (2026-10-11)


### ⚠ BREAKING CHANGES

* **auth:** adopt canonical authorization and cluster identities ([#453](https://github.com/gitstore-dev/GitStore/issues/453))

### Features

* **auth:** adopt canonical authorization and cluster identities ([#453](https://github.com/gitstore-dev/GitStore/issues/453)) ([4c16dbc](https://github.com/gitstore-dev/GitStore/commit/4c16dbc53feff278605ca3f3eadf4578a966bd46))
* **auth:** authorize every complete*Deletion mutation as &lt;kind&gt;.purge ([#478](https://github.com/gitstore-dev/GitStore/issues/478)) ([aa839a6](https://github.com/gitstore-dev/GitStore/commit/aa839a6463297b1c33531aef47bfca81861679cf))
* **category:** scope products to resolved subtree ([#480](https://github.com/gitstore-dev/GitStore/issues/480)) ([41e68ff](https://github.com/gitstore-dev/GitStore/commit/41e68ff39c4791f6750d358531e4e57ea45144b7))


### Bug Fixes

* **api:** align namespace and repository generation semantics ([#483](https://github.com/gitstore-dev/GitStore/issues/483)) ([9eb0f6b](https://github.com/gitstore-dev/GitStore/commit/9eb0f6b4aa21fb55e397ada65f461ea88d45b2e7))
* **lifecycle:** align namespace and repository Git-backed deletion ([#485](https://github.com/gitstore-dev/GitStore/issues/485)) ([91ffa11](https://github.com/gitstore-dev/GitStore/commit/91ffa11eadf35d0448af286f4f5034aede820ef2))
* preserve CDC ordering and concurrent Product updates ([#486](https://github.com/gitstore-dev/GitStore/issues/486)) ([b11da97](https://github.com/gitstore-dev/GitStore/commit/b11da979e1556ef066ae683992675eaa03aaf16d))

## [0.1.0-alpha.6](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.5...v0.1.0-alpha.6) (2026-10-09)


### ⚠ BREAKING CHANGES

* **api:** Category.path/depth and DeleteCategoryPayload.deletedCategoryId/ orphanedProductIds are removed; Namespace mutation errors use the shared envelope codes; RESOURCE_VERSION_CONFLICT is folded into CONFLICT; category reads and mutations require the categoryTaxonomy.* actions. Roll out the API before the controllers.
* **config:** the retired `api.auth.*` API config namespace and `GITSTORE_API__AUTH__*` environment-variable namespace now fail startup with a current-path error instead of silently falling back. Retired endpoint-limit keys `api.*.limits.body_bytes`/`document_bytes` and their `GITSTORE_API__*__LIMITS__*_BYTES` environment variables are also rejected in favor of `body_size`/`document_size`. Focused runtime tests cover representative auth and endpoint-limit removals; this does not certify rejection for every historical config key. Operators must update `config.toml` and `GITSTORE_*` environment variables before upgrading. Historical highlights only (these mappings reflect the earlier migration, not current configuration names or migration instructions; see `docs/configuration.md` for current configuration): auth.* -> api.auth.* (gitstore-api); auth.jwt.duration -> api.auth.jwt.ttl; auth.grpc.hmac_secret / GITSTORE_AUTH__GRPC__HMAC_SECRET -> grpc_auth.hmac_secret / GITSTORE_GRPC_AUTH__HMAC_SECRET (shared); datastore.* -> api.datastore.*; watch.namespace.* -> api.watch.journal.* (readers_enabled/materializer_enabled/cdc_retention_seconds/bucket_size removed); git.grpc.uri -> api.git_service.uri; grpc.port -> git_service. grpc_port; git.data_dir -> git_service.data_dir; git.repo.max_file_size / max_pack_size_bytes removed in favor of shared push_limits.max_file_size / max_pack_size (IEC size strings); hooks.git_receive_pack.* removed (always on); schema_validation.* / admission_control.* folded into git_service.validation.timeout / git_service.admission.branch_pattern; catalog_service.uri -> git_service.catalog.uri (now dns:///host:port); api.rate_limit_per_second/burst -> api.rate_limit.per_second/burst; controller.api_client.requests_per_second/burst -> controller.api_client.rate_limit.per_second/burst.
* **api:** the config.go `features.namespace_repository_fence` key and the GITSTORE_FEATURES__NAMESPACE_REPOSITORY_FENCE environment variable are no longer recognised; config.Load() now fails startup with a clear error if either is present, instead of silently ignoring them. The NAMESPACE_REPOSITORY_FENCE_DISABLED GraphQL error code is removed, along with NamespaceRepositoryFenceMode/NamespaceRepositoryFenceEnabled() and the empty Features/FeatureConfig struct.

### Features

* **api:** Git-backed category mutations, subtree filter and shared mutation error envelope ([#383](https://github.com/gitstore-dev/GitStore/issues/383)) ([d5f4d2a](https://github.com/gitstore-dev/GitStore/commit/d5f4d2aa4dccb42f4c9a4ffc4fd07cf024c033bd))


### Bug Fixes

* **api:** align namespace completion and delete input shapes with other kinds ([#461](https://github.com/gitstore-dev/GitStore/issues/461)) ([df6d841](https://github.com/gitstore-dev/GitStore/commit/df6d8416136b3e891fef94461decba0a860257f6))
* **api:** align Product Git mutations with admission ([#475](https://github.com/gitstore-dev/GitStore/issues/475)) ([b004f34](https://github.com/gitstore-dev/GitStore/commit/b004f34625178c2e450b53a86f086eecea43fa32))
* **api:** make namespace repository fence always on and remove TransferRepository ([#457](https://github.com/gitstore-dev/GitStore/issues/457)) ([b01979a](https://github.com/gitstore-dev/GitStore/commit/b01979ac605ccbd51288b1e89012094c4a852bcf))
* **api:** repair admission after API commits ([#473](https://github.com/gitstore-dev/GitStore/issues/473)) ([7cbb06a](https://github.com/gitstore-dev/GitStore/commit/7cbb06a1503c0584e2d7d224d62434301345a4ec))
* **controller:** complete namespace deletion with the current payload shape ([#456](https://github.com/gitstore-dev/GitStore/issues/456)) ([9bd7b87](https://github.com/gitstore-dev/GitStore/commit/9bd7b877a11d7a79377760534be4858d37837809))
* **scylla:** correct projection kind attribution ([#474](https://github.com/gitstore-dev/GitStore/issues/474)) ([04b523d](https://github.com/gitstore-dev/GitStore/commit/04b523deb3048959232fe4fc8b4655425e1ea82b))


### Documentation

* **adr:** define ADR status lifecycle and mark implemented decisions accepted ([#460](https://github.com/gitstore-dev/GitStore/issues/460)) ([4012a14](https://github.com/gitstore-dev/GitStore/commit/4012a14889edd5b1ad09338577197e81077b51fb))


### Code Refactoring

* **config:** group configuration by service and normalize durations, sizes and names ([#458](https://github.com/gitstore-dev/GitStore/issues/458)) ([ee19e7d](https://github.com/gitstore-dev/GitStore/commit/ee19e7d111b2b6dbde7c8e8ee8fd32b35603c6fc))

## [0.1.0-alpha.5](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.4...v0.1.0-alpha.5) (2026-10-05)


### ⚠ BREAKING CHANGES

* **controller:** bound recovery and harden capacity execution ([#452](https://github.com/gitstore-dev/GitStore/issues/452))

### Bug Fixes

* **controller:** bound recovery and harden capacity execution ([#452](https://github.com/gitstore-dev/GitStore/issues/452)) ([a97363a](https://github.com/gitstore-dev/GitStore/commit/a97363a503db8652cb718c8e3ce14c72ec8e9484))
* **gitctl:** surface the real cause of enroll-serviceaccount bootstrap login failures ([#448](https://github.com/gitstore-dev/GitStore/issues/448)) ([995f44a](https://github.com/gitstore-dev/GitStore/commit/995f44a7db21118aee7f5a171896031af9509b45))


### Documentation

* **spec:** roll up Status flips for 055, 058, 060-063 ([#450](https://github.com/gitstore-dev/GitStore/issues/450)) ([63aea4d](https://github.com/gitstore-dev/GitStore/commit/63aea4d6090c111026fdeeccdcaa5269a6e8a76b))

## [0.1.0-alpha.4](https://github.com/gitstore-dev/GitStore/compare/v1.0.0-alpha.3...v0.1.0-alpha.4) (2026-10-04)


### ⚠ BREAKING CHANGES

* **secrets:** File credentialsRef requires a typed wrapper and controller configuration uses canonical nested keys without legacy aliases.
* **catalog:** require Product spec.title, drop totalCount from connections ([#437](https://github.com/gitstore-dev/GitStore/issues/437))
* **api:** MetadataInput is renamed to ObjectMetaInput; ServiceAccount mutation payloads are reshaped to object-typed (serviceAccount/tokenRequest); TokenRequestSpec input becomes TokenRequestSpecInput with audiences/ expirationSeconds; TokenRequestStatus.expiresAt becomes expirationTimestamp.
* **api:** clients must migrate to metadata.name, metadata.namespace, spec.defaultBranch, status.resolved.{storagePath,storageClass}, and NamespaceBy.name; createdBy/updatedBy audit fields have no replacement and are no longer exposed over GraphQL.

### Features

* **api:** ADR-0010 §14 ownership assignment and transfer foundation ([#433](https://github.com/gitstore-dev/GitStore/issues/433)) ([2f50d2e](https://github.com/gitstore-dev/GitStore/commit/2f50d2e716a0614f7f232e3feb38939c14e0ba07))
* **api:** controller-manager service-account authentication (spec 061) ([#409](https://github.com/gitstore-dev/GitStore/issues/409)) ([874f27d](https://github.com/gitstore-dev/GitStore/commit/874f27ddb9eceb5aec20b28f45da14242fadb54b))
* **api:** object-typed ServiceAccount surface and unified ObjectMetaInput ([#429](https://github.com/gitstore-dev/GitStore/issues/429)) ([9a13196](https://github.com/gitstore-dev/GitStore/commit/9a13196ad23c70c3af687e2d9538baee7b706c51))
* **auth:** add oidc-jwt provider and optional Hydra/Kratos reference OIDC stack (spec 059) ([#401](https://github.com/gitstore-dev/GitStore/issues/401)) ([0d6041f](https://github.com/gitstore-dev/GitStore/commit/0d6041fa3d75d03e336b37f07800c1b413e09e71))
* **auth:** complete local multi-user static-users migration ([#405](https://github.com/gitstore-dev/GitStore/issues/405)) ([5325b97](https://github.com/gitstore-dev/GitStore/commit/5325b97cbecee8395a22a1f72a4d01c6cdd45da5))
* **capacity:** harden namespace watch production gate ([#416](https://github.com/gitstore-dev/GitStore/issues/416)) ([c9b2424](https://github.com/gitstore-dev/GitStore/commit/c9b24248912c53fd42f368256435f09f6162d81b))
* centralize git authorization context ([#414](https://github.com/gitstore-dev/GitStore/issues/414)) ([1e49049](https://github.com/gitstore-dev/GitStore/commit/1e4904992bb6e7c5c096f770d02ba2f731ecee17))
* **ci:** add Release Please for automated semver releases ([#384](https://github.com/gitstore-dev/GitStore/issues/384)) ([4abcb47](https://github.com/gitstore-dev/GitStore/commit/4abcb4761d48a1b1ce1b8733ff3b02053b82a189))
* **config:** add shared local compose profile ([#410](https://github.com/gitstore-dev/GitStore/issues/410)) ([a1ba400](https://github.com/gitstore-dev/GitStore/commit/a1ba400a2dcfa39cdfd9b0202e38eb601f58ac9c))
* **config:** support additive config-file overlays in api and controller-manager ([#442](https://github.com/gitstore-dev/GitStore/issues/442)) ([598a635](https://github.com/gitstore-dev/GitStore/commit/598a635071b108dfed918e10275075ab734005b3))
* **namespace:** add durable namespace watch contract ([#371](https://github.com/gitstore-dev/GitStore/issues/371)) ([b065762](https://github.com/gitstore-dev/GitStore/commit/b0657625c99a5835e8ac92bb8dad09893f29e0f8))
* **namespace:** enforce admission matrix ([#370](https://github.com/gitstore-dev/GitStore/issues/370)) ([b6d7c48](https://github.com/gitstore-dev/GitStore/commit/b6d7c48a44159b1a1af331e4aa01cae830027332))
* product category and readiness reconciliation ([#426](https://github.com/gitstore-dev/GitStore/issues/426)) ([0a38bd9](https://github.com/gitstore-dev/GitStore/commit/0a38bd9c91ae6254b88605103c8ecfead78045c0))
* **product:** add git-backed lifecycle foundations ([#380](https://github.com/gitstore-dev/GitStore/issues/380)) ([7fd2a80](https://github.com/gitstore-dev/GitStore/commit/7fd2a80d5e084d6452b9e11d90887d60255bf079))
* **repository:** add Git-backed lifecycle and durable watches ([#394](https://github.com/gitstore-dev/GitStore/issues/394)) ([84b7bb4](https://github.com/gitstore-dev/GitStore/commit/84b7bb4d5b86dc64dce0a8729e10e5e44f00ae0a))
* **secrets:** implement typed references and renewable controller credentials ([#439](https://github.com/gitstore-dev/GitStore/issues/439)) ([edb2d5e](https://github.com/gitstore-dev/GitStore/commit/edb2d5e62979f5e4f233f61b4addc116c46927c5))


### Bug Fixes

* **api:** resolve Product watch bootstrap bug, namespace quarantine, and add resource JSON schemas ([#415](https://github.com/gitstore-dev/GitStore/issues/415)) ([533a298](https://github.com/gitstore-dev/GitStore/commit/533a298434a4f5b84511eaaac0e0c612456a36ce))
* **api:** resource-specific status mutations, dead-code removal, and uid/id consistency ([#425](https://github.com/gitstore-dev/GitStore/issues/425)) ([42f7e95](https://github.com/gitstore-dev/GitStore/commit/42f7e95bfba16080352d899b56463f5e6663f094))
* **catalog:** require Product spec.title, drop totalCount from connections ([#437](https://github.com/gitstore-dev/GitStore/issues/437)) ([0717142](https://github.com/gitstore-dev/GitStore/commit/07171428837a0d289663c2d0175fe1883b69fff4))
* **ci:** activate prerelease versioning and bound initial release history ([#386](https://github.com/gitstore-dev/GitStore/issues/386)) ([09dde6d](https://github.com/gitstore-dev/GitStore/commit/09dde6db7acb74b4dda2bddf64d6c0f43da485ee))
* **ci:** don't emit an invalid sha tag on tag-triggered builds ([#389](https://github.com/gitstore-dev/GitStore/issues/389)) ([0238038](https://github.com/gitstore-dev/GitStore/commit/023803879aa38dfe03656acb9ef52d6970fc5807))
* **ci:** reseed manifest to 0.1.0-alpha.0 (minor-anchored, patch=0) ([#387](https://github.com/gitstore-dev/GitStore/issues/387)) ([eeb16fa](https://github.com/gitstore-dev/GitStore/commit/eeb16fa8fe3e4b2e468d2167325a29f5267a2033))
* **config:** remove dead cache.ttl key and wire auth.userdir.provider ([#411](https://github.com/gitstore-dev/GitStore/issues/411)) ([d4ba8dc](https://github.com/gitstore-dev/GitStore/commit/d4ba8dc9b406e205345bb4a3b26013d40eb50bbd))
* **controller-manager:** stop Repository/CategoryTaxonomy/Namespace reconcile self-trigger loops ([#428](https://github.com/gitstore-dev/GitStore/issues/428)) ([8fef66d](https://github.com/gitstore-dev/GitStore/commit/8fef66ddc96bcaabb07a767b33724d4db8e60a48))
* converge concurrent File admissions ([#402](https://github.com/gitstore-dev/GitStore/issues/402)) ([169ae20](https://github.com/gitstore-dev/GitStore/commit/169ae209bf25b65b5bc90474ba3121506c0e3216))
* de-flake CategoryTaxonomy cycle detection and Collection push tests ([#391](https://github.com/gitstore-dev/GitStore/issues/391)) ([c16f0f0](https://github.com/gitstore-dev/GitStore/commit/c16f0f046e569db2c604f1c8eb922930242ebff6))
* **deps:** patch open Dependabot/code-scanning security alerts ([#396](https://github.com/gitstore-dev/GitStore/issues/396)) ([b4af524](https://github.com/gitstore-dev/GitStore/commit/b4af5243e61243a3995e3bf30b8dfcbf848b1804))
* enforce File production-readiness boundaries ([#400](https://github.com/gitstore-dev/GitStore/issues/400)) ([c0fc464](https://github.com/gitstore-dev/GitStore/commit/c0fc464e107493753e9ad079b25e973b9806c1d0))
* EnsureSystemRepository now provisions gitstore-system on a fresh namespace ([#408](https://github.com/gitstore-dev/GitStore/issues/408)) ([f52a700](https://github.com/gitstore-dev/GitStore/commit/f52a700ce5e0e0a06d360169bfa5e76129448249))
* forward OwnerReferenceStore/CategoryTaxonomyDeletionStore through InstrumentedDatastore ([#406](https://github.com/gitstore-dev/GitStore/issues/406)) ([482b650](https://github.com/gitstore-dev/GitStore/commit/482b65081eca69150eeaa669dd9e0ff36875b23f))
* guard catalog deletes by resource version ([#399](https://github.com/gitstore-dev/GitStore/issues/399)) ([5ae2040](https://github.com/gitstore-dev/GitStore/commit/5ae204019a8d82ac64c9806ed438f12bb0e731d5))
* match condition-status casing to the GraphQL wire enum in CategoryTaxonomy reconciler ([#397](https://github.com/gitstore-dev/GitStore/issues/397)) ([64f507b](https://github.com/gitstore-dev/GitStore/commit/64f507b40a959dc737b76708c36e1ee8d8d203e9))
* match Namespace condition-status casing to the GraphQL wire enum ([#404](https://github.com/gitstore-dev/GitStore/issues/404)) ([9a254d1](https://github.com/gitstore-dev/GitStore/commit/9a254d1b638f302b61c1b9a4fb04c838312bc449))
* **release:** stop breaking changes from bumping major pre-1.0 ([#443](https://github.com/gitstore-dev/GitStore/issues/443)) ([569bb62](https://github.com/gitstore-dev/GitStore/commit/569bb62905d6233ba55afd59a2d9f21c0343cea6))
* resolve controller-manager and API shutdown test flakes ([#435](https://github.com/gitstore-dev/GitStore/issues/435)) ([0f87057](https://github.com/gitstore-dev/GitStore/commit/0f87057d87be3f5ab00e7c7b3a58cab36699f2eb))
* resolve Qodana findings and remove two dead proto fields ([#432](https://github.com/gitstore-dev/GitStore/issues/432)) ([5f5ee2a](https://github.com/gitstore-dev/GitStore/commit/5f5ee2a9c6552745bf1fe3eb2e8ab3fd22fe2cae))
* scope resource deletion to owning ref, de-flake DoesNotExist selector test ([#393](https://github.com/gitstore-dev/GitStore/issues/393)) ([d7af026](https://github.com/gitstore-dev/GitStore/commit/d7af026912f9a753c1acdf42adc03d4324c380eb))
* sort memdb label-selector matches and de-flake TestCollection_SelectorNotIn ([#407](https://github.com/gitstore-dev/GitStore/issues/407)) ([755a84c](https://github.com/gitstore-dev/GitStore/commit/755a84cc4878ccc12e529732713b9a3ea75e3c0d))


### Performance Improvements

* **namespace:** share watch tailer and add capacity harness ([#412](https://github.com/gitstore-dev/GitStore/issues/412)) ([ff28ca7](https://github.com/gitstore-dev/GitStore/commit/ff28ca7749f21d2175d9d9b14a14c0716b73a825))


### Documentation

* add ADR 0012 (admin/storefront endpoints) and ADR 0013 (Markdown IR) ([#434](https://github.com/gitstore-dev/GitStore/issues/434)) ([a7871e3](https://github.com/gitstore-dev/GitStore/commit/a7871e3484eabae6501d8ff555aa09f3c17a86d0))
* add ADRs for catalog release, lifecycle hooks, CRDs and controller fencing ([#438](https://github.com/gitstore-dev/GitStore/issues/438)) ([d065d08](https://github.com/gitstore-dev/GitStore/commit/d065d0808800fb4ce253aa29f92ef0d867c81d53))
* add production-readiness testing runbook ([#398](https://github.com/gitstore-dev/GitStore/issues/398)) ([66ea844](https://github.com/gitstore-dev/GitStore/commit/66ea844ef4c9dc21576500cd5b29d47e01ca1303))
* add secret material ADRs and authorization docs for spec 063 ([#431](https://github.com/gitstore-dev/GitStore/issues/431)) ([f384044](https://github.com/gitstore-dev/GitStore/commit/f3840447aaea1bc2d1ee140ccf87fcf937c95cca))
* flag gitstore-dev/quickstart drift risk in AGENTS.md ([#445](https://github.com/gitstore-dev/GitStore/issues/445)) ([f563e4c](https://github.com/gitstore-dev/GitStore/commit/f563e4cc8464e4fe16f1a30766c80f949bb7474d))
* introduce custom seller and buyer workflows with lifecycle management ([#422](https://github.com/gitstore-dev/GitStore/issues/422)) ([ab18f75](https://github.com/gitstore-dev/GitStore/commit/ab18f752b662582a73b6f65a9b377d576baf990f))
* **release:** fix inaccurate claim about local git rebase dropping empty commits ([a200143](https://github.com/gitstore-dev/GitStore/commit/a200143fe6e11d5de94f7dc9b9a61b39dfaaa947))
* **release:** warn that --allow-empty Release-As commits get dropped by rebase-merge ([9a72efe](https://github.com/gitstore-dev/GitStore/commit/9a72efe78df37d7ba46ff9379be5c89590b29e77))


### Miscellaneous

* release main ([ff3c7c0](https://github.com/gitstore-dev/GitStore/commit/ff3c7c09e872641163443394ddd8d1c963e10896))

## [1.0.0-alpha.3](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.3...v1.0.0-alpha.3) (2026-09-18)


### ⚠ BREAKING CHANGES

* **api:** clients must migrate to metadata.name, metadata.namespace, spec.defaultBranch, status.resolved.{storagePath,storageClass}, and NamespaceBy.name; createdBy/updatedBy audit fields have no replacement and are no longer exposed over GraphQL.

### Features

* **auth:** add oidc-jwt provider and optional Hydra/Kratos reference OIDC stack (spec 059) ([#401](https://github.com/gitstore-dev/GitStore/issues/401)) ([0d6041f](https://github.com/gitstore-dev/GitStore/commit/0d6041fa3d75d03e336b37f07800c1b413e09e71))
* **product:** add git-backed lifecycle foundations ([#380](https://github.com/gitstore-dev/GitStore/issues/380)) ([7fd2a80](https://github.com/gitstore-dev/GitStore/commit/7fd2a80d5e084d6452b9e11d90887d60255bf079))
* **repository:** add Git-backed lifecycle and durable watches ([#394](https://github.com/gitstore-dev/GitStore/issues/394)) ([84b7bb4](https://github.com/gitstore-dev/GitStore/commit/84b7bb4d5b86dc64dce0a8729e10e5e44f00ae0a))


### Bug Fixes

* **api:** resource-specific status mutations, dead-code removal, and uid/id consistency ([#425](https://github.com/gitstore-dev/GitStore/issues/425)) ([42f7e95](https://github.com/gitstore-dev/GitStore/commit/42f7e95bfba16080352d899b56463f5e6663f094))


### Documentation

* introduce custom seller and buyer workflows with lifecycle management ([#422](https://github.com/gitstore-dev/GitStore/issues/422)) ([ab18f75](https://github.com/gitstore-dev/GitStore/commit/ab18f752b662582a73b6f65a9b377d576baf990f))

## [0.1.0-alpha.3](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.2...v0.1.0-alpha.3) (2026-09-04)


### Features

* **api:** controller-manager service-account authentication (spec 061) ([#409](https://github.com/gitstore-dev/GitStore/issues/409)) ([874f27d](https://github.com/gitstore-dev/GitStore/commit/874f27ddb9eceb5aec20b28f45da14242fadb54b))
* **auth:** complete local multi-user static-users migration ([#405](https://github.com/gitstore-dev/GitStore/issues/405)) ([5325b97](https://github.com/gitstore-dev/GitStore/commit/5325b97cbecee8395a22a1f72a4d01c6cdd45da5))
* **capacity:** harden namespace watch production gate ([#416](https://github.com/gitstore-dev/GitStore/issues/416)) ([c9b2424](https://github.com/gitstore-dev/GitStore/commit/c9b24248912c53fd42f368256435f09f6162d81b))
* centralize git authorization context ([#414](https://github.com/gitstore-dev/GitStore/issues/414)) ([1e49049](https://github.com/gitstore-dev/GitStore/commit/1e4904992bb6e7c5c096f770d02ba2f731ecee17))
* **config:** add shared local compose profile ([#410](https://github.com/gitstore-dev/GitStore/issues/410)) ([a1ba400](https://github.com/gitstore-dev/GitStore/commit/a1ba400a2dcfa39cdfd9b0202e38eb601f58ac9c))
* **namespace:** add durable namespace watch contract ([#371](https://github.com/gitstore-dev/GitStore/issues/371)) ([b065762](https://github.com/gitstore-dev/GitStore/commit/b0657625c99a5835e8ac92bb8dad09893f29e0f8))
* **namespace:** enforce admission matrix ([#370](https://github.com/gitstore-dev/GitStore/issues/370)) ([b6d7c48](https://github.com/gitstore-dev/GitStore/commit/b6d7c48a44159b1a1af331e4aa01cae830027332))


### Bug Fixes

* **api:** resolve Product watch bootstrap bug, namespace quarantine, and add resource JSON schemas ([#415](https://github.com/gitstore-dev/GitStore/issues/415)) ([533a298](https://github.com/gitstore-dev/GitStore/commit/533a298434a4f5b84511eaaac0e0c612456a36ce))
* **config:** remove dead cache.ttl key and wire auth.userdir.provider ([#411](https://github.com/gitstore-dev/GitStore/issues/411)) ([d4ba8dc](https://github.com/gitstore-dev/GitStore/commit/d4ba8dc9b406e205345bb4a3b26013d40eb50bbd))
* converge concurrent File admissions ([#402](https://github.com/gitstore-dev/GitStore/issues/402)) ([169ae20](https://github.com/gitstore-dev/GitStore/commit/169ae209bf25b65b5bc90474ba3121506c0e3216))
* de-flake CategoryTaxonomy cycle detection and Collection push tests ([#391](https://github.com/gitstore-dev/GitStore/issues/391)) ([c16f0f0](https://github.com/gitstore-dev/GitStore/commit/c16f0f046e569db2c604f1c8eb922930242ebff6))
* **deps:** patch open Dependabot/code-scanning security alerts ([#396](https://github.com/gitstore-dev/GitStore/issues/396)) ([b4af524](https://github.com/gitstore-dev/GitStore/commit/b4af5243e61243a3995e3bf30b8dfcbf848b1804))
* enforce File production-readiness boundaries ([#400](https://github.com/gitstore-dev/GitStore/issues/400)) ([c0fc464](https://github.com/gitstore-dev/GitStore/commit/c0fc464e107493753e9ad079b25e973b9806c1d0))
* EnsureSystemRepository now provisions gitstore-system on a fresh namespace ([#408](https://github.com/gitstore-dev/GitStore/issues/408)) ([f52a700](https://github.com/gitstore-dev/GitStore/commit/f52a700ce5e0e0a06d360169bfa5e76129448249))
* forward OwnerReferenceStore/CategoryTaxonomyDeletionStore through InstrumentedDatastore ([#406](https://github.com/gitstore-dev/GitStore/issues/406)) ([482b650](https://github.com/gitstore-dev/GitStore/commit/482b65081eca69150eeaa669dd9e0ff36875b23f))
* guard catalog deletes by resource version ([#399](https://github.com/gitstore-dev/GitStore/issues/399)) ([5ae2040](https://github.com/gitstore-dev/GitStore/commit/5ae204019a8d82ac64c9806ed438f12bb0e731d5))
* match condition-status casing to the GraphQL wire enum in CategoryTaxonomy reconciler ([#397](https://github.com/gitstore-dev/GitStore/issues/397)) ([64f507b](https://github.com/gitstore-dev/GitStore/commit/64f507b40a959dc737b76708c36e1ee8d8d203e9))
* match Namespace condition-status casing to the GraphQL wire enum ([#404](https://github.com/gitstore-dev/GitStore/issues/404)) ([9a254d1](https://github.com/gitstore-dev/GitStore/commit/9a254d1b638f302b61c1b9a4fb04c838312bc449))
* scope resource deletion to owning ref, de-flake DoesNotExist selector test ([#393](https://github.com/gitstore-dev/GitStore/issues/393)) ([d7af026](https://github.com/gitstore-dev/GitStore/commit/d7af026912f9a753c1acdf42adc03d4324c380eb))
* sort memdb label-selector matches and de-flake TestCollection_SelectorNotIn ([#407](https://github.com/gitstore-dev/GitStore/issues/407)) ([755a84c](https://github.com/gitstore-dev/GitStore/commit/755a84cc4878ccc12e529732713b9a3ea75e3c0d))


### Performance Improvements

* **namespace:** share watch tailer and add capacity harness ([#412](https://github.com/gitstore-dev/GitStore/issues/412)) ([ff28ca7](https://github.com/gitstore-dev/GitStore/commit/ff28ca7749f21d2175d9d9b14a14c0716b73a825))


### Documentation

* add production-readiness testing runbook ([#398](https://github.com/gitstore-dev/GitStore/issues/398)) ([66ea844](https://github.com/gitstore-dev/GitStore/commit/66ea844ef4c9dc21576500cd5b29d47e01ca1303))

## [0.1.0-alpha.2](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.1...v0.1.0-alpha.2) (2026-08-29)


### Bug Fixes

* **ci:** don't emit an invalid sha tag on tag-triggered builds ([#389](https://github.com/gitstore-dev/GitStore/issues/389)) ([0238038](https://github.com/gitstore-dev/GitStore/commit/023803879aa38dfe03656acb9ef52d6970fc5807))

## [0.1.0-alpha.1](https://github.com/gitstore-dev/GitStore/compare/v0.1.0-alpha.0...v0.1.0-alpha.1) (2026-08-29)


### Features

* **ci:** add Release Please for automated semver releases ([#384](https://github.com/gitstore-dev/GitStore/issues/384)) ([4abcb47](https://github.com/gitstore-dev/GitStore/commit/4abcb4761d48a1b1ce1b8733ff3b02053b82a189))


### Bug Fixes

* **ci:** activate prerelease versioning and bound initial release history ([#386](https://github.com/gitstore-dev/GitStore/issues/386)) ([09dde6d](https://github.com/gitstore-dev/GitStore/commit/09dde6db7acb74b4dda2bddf64d6c0f43da485ee))
* **ci:** reseed manifest to 0.1.0-alpha.0 (minor-anchored, patch=0) ([#387](https://github.com/gitstore-dev/GitStore/issues/387)) ([eeb16fa](https://github.com/gitstore-dev/GitStore/commit/eeb16fa8fe3e4b2e468d2167325a29f5267a2033))
