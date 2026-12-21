# Changelog

## [0.12.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.11.0...v0.12.0) (2026-12-21)


### Added

* **app:** add auto_review.daily_cap and max_per_pr, to turn off the daily cap and cap each pull request ([#37](https://github.com/CruGlobal/terraform-provider-autopilot/issues/37)) ([6bf2eda](https://github.com/CruGlobal/terraform-provider-autopilot/commit/6bf2edae9c4be76e34a43a223e0d2fb0bb4e4857))


### Changed

* build with Go 1.27.5 and golang.org/x/net v0.64.0 ([#38](https://github.com/CruGlobal/terraform-provider-autopilot/issues/38)) ([28b6e59](https://github.com/CruGlobal/terraform-provider-autopilot/commit/28b6e599e820e09df2cd45a9cefaa0cb12864395))

## [0.11.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.10.0...v0.11.0) (2026-11-19)


### Added

* **app:** add auto_review.bots, the bot accounts whose pull requests an app's automatic reviews take ([#35](https://github.com/CruGlobal/terraform-provider-autopilot/issues/35)) ([45713f6](https://github.com/CruGlobal/terraform-provider-autopilot/commit/45713f6f66c6842d016b8bfd30dba2c00d41c76d))
* **app:** add auto_review.own_prs, how the review gate treats AutoPilot's own pull requests ([#32](https://github.com/CruGlobal/terraform-provider-autopilot/issues/32)) ([2b17528](https://github.com/CruGlobal/terraform-provider-autopilot/commit/2b175283c00a8349dac4e0bc7010e381235c9aec))
* **app:** add review_model and review_effort, the model and effort of an app's reviews ([#33](https://github.com/CruGlobal/terraform-provider-autopilot/issues/33)) ([11698f2](https://github.com/CruGlobal/terraform-provider-autopilot/commit/11698f2ff3584ed4520628cf361ff5ea62a1c03c))

## [0.10.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.9.0...v0.10.0) (2026-11-17)


### Added

* **app:** add auto_review.gate, which turns on AutoPilot's review gate check ([#30](https://github.com/CruGlobal/terraform-provider-autopilot/issues/30)) ([65cea4b](https://github.com/CruGlobal/terraform-provider-autopilot/commit/65cea4b9f9f52e186a4110c19169bb380db745aa))
* **app:** add propose_review_rules ([#28](https://github.com/CruGlobal/terraform-provider-autopilot/issues/28)) ([dc5c86a](https://github.com/CruGlobal/terraform-provider-autopilot/commit/dc5c86ad6cd72fa8f572948c6879a3ad4affda8d))


### Changed

* build with Go 1.26.11 ([#31](https://github.com/CruGlobal/terraform-provider-autopilot/issues/31)) ([9cc9c14](https://github.com/CruGlobal/terraform-provider-autopilot/commit/9cc9c14ae33065fc676672849db9e4bc9b2832e6))

## [0.9.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.8.0...v0.9.0) (2026-11-04)


### Added

* **sender:** add may_send_urgent, whether a sender's tasks may be urgent ([#26](https://github.com/CruGlobal/terraform-provider-autopilot/issues/26)) ([f78fd68](https://github.com/CruGlobal/terraform-provider-autopilot/commit/f78fd68bbd1f7b9558c801c8f16149c53336e267))

## [0.8.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.7.0...v0.8.0) (2026-10-30)


### Added

* **app:** add work_item_projects, max_reviews_per_day and approve_as_user ([#24](https://github.com/CruGlobal/terraform-provider-autopilot/issues/24)) ([ac3d0b7](https://github.com/CruGlobal/terraform-provider-autopilot/commit/ac3d0b7cd0bfc76d8ae07a94000e3f65253c525c))

## [0.7.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.6.0...v0.7.0) (2026-10-29)


### Added

* **app:** add review_also_reads, other repositories an app's reviews also read, read-only ([#22](https://github.com/CruGlobal/terraform-provider-autopilot/issues/22)) ([3384071](https://github.com/CruGlobal/terraform-provider-autopilot/commit/3384071f36c42a77c3269663e25182b8fbca16cd))

## [0.6.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.5.0...v0.6.0) (2026-10-29)


### Added

* **app:** add auto_review.workflows, the GitHub Actions workflows that may ask for an app's automatic review ([#20](https://github.com/CruGlobal/terraform-provider-autopilot/issues/20)) ([6e09c8b](https://github.com/CruGlobal/terraform-provider-autopilot/commit/6e09c8b71d9c0765375d3d3234d3beb7d12a6ee4))

## [0.5.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.4.0...v0.5.0) (2026-10-26)


### Added

* **app:** add auto_review, for pull request reviews AutoPilot starts on its own ([#18](https://github.com/CruGlobal/terraform-provider-autopilot/issues/18)) ([3ef3055](https://github.com/CruGlobal/terraform-provider-autopilot/commit/3ef30550172213b962fb7766862bd5530a680df4))

## [0.4.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.3.1...v0.4.0) (2026-10-26)


### Added

* **app:** add approve_up_to to accepts entries, a ceiling on what reviews may approve ([#16](https://github.com/CruGlobal/terraform-provider-autopilot/issues/16)) ([bc06576](https://github.com/CruGlobal/terraform-provider-autopilot/commit/bc06576c931474afcc1230a7eb0b947229d5c98c))
* **app:** allow worker_image = "ruby-browser", the opt-in image for Rails system tests ([#17](https://github.com/CruGlobal/terraform-provider-autopilot/issues/17)) ([f4a5d62](https://github.com/CruGlobal/terraform-provider-autopilot/commit/f4a5d6203fdbc99d3bd5d7caeec44892155ccae7))
* **app:** let reviews from GitHub decide, and add can_decide_own_pr to accepts entries ([#14](https://github.com/CruGlobal/terraform-provider-autopilot/issues/14)) ([f5e0890](https://github.com/CruGlobal/terraform-provider-autopilot/commit/f5e08908335e6af1192e4acf49d5252cb8e1f885))

## [0.3.1](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.3.0...v0.3.1) (2026-10-22)


### Changed

* build with Go 1.26.10 ([#12](https://github.com/CruGlobal/terraform-provider-autopilot/issues/12)) ([7ca5e4f](https://github.com/CruGlobal/terraform-provider-autopilot/commit/7ca5e4fe844ae9870a4873644d53741819303c0c))

## [0.3.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.2.0...v0.3.0) (2026-10-20)


### Added

* **app:** choose each app's worker image and size ([#9](https://github.com/CruGlobal/terraform-provider-autopilot/issues/9)) ([f18ed9b](https://github.com/CruGlobal/terraform-provider-autopilot/commit/f18ed9bbd96ac5e5ebcd2d7884c13150fab6454b))

## [0.2.0](https://github.com/CruGlobal/terraform-provider-autopilot/compare/v0.1.0...v0.2.0) (2026-10-16)


### ⚠ BREAKING CHANGES

* refuse a provider that mixes the block and the environment ([#5](https://github.com/CruGlobal/terraform-provider-autopilot/issues/5))

### Added

* add the credential policy to autopilot_app ([#6](https://github.com/CruGlobal/terraform-provider-autopilot/issues/6)) ([6e78c1f](https://github.com/CruGlobal/terraform-provider-autopilot/commit/6e78c1f20764f9154f22455fb0a430c464d12704))
* **app:** add can_auto_merge to accepts entries ([#8](https://github.com/CruGlobal/terraform-provider-autopilot/issues/8)) ([2562bd1](https://github.com/CruGlobal/terraform-provider-autopilot/commit/2562bd1b2adf6909f9bfaac84bc42a865bd08a89))


### Fixed

* refuse a provider that mixes the block and the environment ([#5](https://github.com/CruGlobal/terraform-provider-autopilot/issues/5)) ([5750fe9](https://github.com/CruGlobal/terraform-provider-autopilot/commit/5750fe945e7d1fadf57403d6eef0af8718ec31ca))


### Changed

* build with Go 1.26.9 and golang.org/x/net v0.60.0 ([#4](https://github.com/CruGlobal/terraform-provider-autopilot/issues/4)) ([749837d](https://github.com/CruGlobal/terraform-provider-autopilot/commit/749837dd82292cf3224677109b170cc61b16433b))

## 0.1.0 (2026-10-05)


### Added

* add the AutoPilot provider, with autopilot_sender and autopilot_app ([#1](https://github.com/CruGlobal/terraform-provider-autopilot/issues/1)) ([150d28f](https://github.com/CruGlobal/terraform-provider-autopilot/commit/150d28f3e3645900d9dc24999a7a8366f322cb85))

## Changelog

All notable changes to this project are recorded here by
[release-please](https://github.com/googleapis/release-please) from
Conventional Commit messages.
