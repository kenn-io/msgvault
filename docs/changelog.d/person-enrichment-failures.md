### Bug fixes

- msgvault now starts when an enrichment setting is wrong or a field it uses was deleted. All enrichment lookups stop, and Settings and `person enrichment status` say why.
- Choose the fields an enrichment provider may fill in by name in Settings. Turning on a provider with a missing or unsupported field is refused with the reason.
- Failed enrichment lookups are tried again after the refresh interval. After a refused API key or an empty balance, lookups resume at the first scheduled run after an hour.
- Editing a field's description no longer stops Exa `people` lookups. For providers that receive descriptions, Settings now says which field needs new consent.
- `person enrichment run` now says whether the person was found and, if not, why. The new `person enrichment history` lists past lookups with their outcomes and costs, and `status` shows each provider's requests today, total cost, and people waiting.
