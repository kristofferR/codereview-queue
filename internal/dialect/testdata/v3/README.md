# v3 evidence corpus

These are short excerpts of public bot output captured on 2026-12-12. Check fixtures retain the app, name, head, outcome and relevant output. Billing links, instructions for agents and unrelated PR text are omitted.

- cubic [clean review](https://github.com/arkrim-tech/filesquid/pull/216), [finding](https://github.com/Chykalophia/Sendbriefs-Docs/pull/30), [clean check](https://github.com/tinfoilsh/confidential-tinfoil-harness/pull/208).
- cubic [incremental check](https://github.com/grimmerk/matchapack/pull/30), [addressed review](https://github.com/TracecatHQ/tracecat/pull/4281), [confidence score](https://github.com/404-PF/commit-echo/pull/507).
- Sourcery [clean review](https://github.com/meltano/sdk/pull/3896), [finding](https://github.com/berniemackie97/Logos/pull/593), [successful check](https://github.com/anchapin/energy-learning-games/pull/50). Success only rules out blocking security issues. Ordinary findings may still exist.
- Sourcery [skipped review](https://github.com/opensoft/openPass-code/pull/100).
- Copilot [approval recommendation](https://github.com/microsoft/omnichannel-ic3core/pull/42#pullrequestreview-6309493714) and [request for closer inspection](https://github.com/kyverno/kyverno/pull/18992#pullrequestreview-6165397634) both have zero open issues. Only the former supplies a clean verdict.
- CodeRabbit [quota notice](https://github.com/openshift/lightspeed-otel-collector/pull/160#issuecomment-7613155669) and [commit coverage marker](https://github.com/Sapd/HeadsetControl/pull/660#issuecomment-7619093307).

## Catalog assumptions

The [cubic full review](https://docs.cubic.dev/account/ai-review-usage) and [Sourcery review](https://docs.sourcery.ai/reviews/anatomy-of-a-review/) commands request a fresh review. [Copilot](https://docs.github.com/en/copilot/how-tos/use-copilot-agents/use-code-review) uses a GitHub review request, so its catalog entry only observes.

The [CodeRabbit](https://www.coderabbit.ai/pricing), [cubic](https://docs.cubic.dev/account/ai-review-usage) and [Sourcery](https://www.sourcery.ai/pricing) public-repository allowances can run out or depend on the account plan. [Greptile](https://www.greptile.com/pricing) and [Macroscope](https://www.macroscope.com/open-source) require separate approval. Eligibility can suggest a reviewer. It never sets a price or enables one.
