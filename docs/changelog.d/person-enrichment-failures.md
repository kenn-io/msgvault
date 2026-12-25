### Bug fixes

- msgvault now starts when an enrichment setting is wrong or a field it uses was deleted. Settings and `person enrichment status` explain what to fix. Other providers can keep running until restart, when all lookups stop if the problem remains.
- In Settings, choose by name which fields an enrichment provider may fill in. If a provider that is on has a deleted or unsupported field, Settings refuses to save it and says why.
- Failed enrichment lookups are tried again after the refresh interval. After a refused API key or an empty balance, lookups resume at the first scheduled run after an hour.
- Editing a field's description no longer stops Exa `people` lookups. For providers that receive descriptions, Settings now says which field needs new consent.
- `person enrichment run` now says whether the person was found and, if not, why. The new `person enrichment history` lists past lookups with their outcomes and costs, and `status` shows each provider's requests today, reported cost, and people waiting. Exa costs are marked as estimates.
