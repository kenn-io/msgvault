### Bug fixes

- Hybrid search now finds messages from a sentence or question. A message can match any of your words, rare words and numbers rank higher, and common words such as "is" and "a" are skipped.
- Hybrid search now keeps a quoted phrase together. `"annual plan"` no longer gives a keyword score to "the plan is annual".
- Semantic and hybrid searches with `to:`, `cc:`, or `bcc:` and a full email address now match only that mailbox. `to:ann@example.com` no longer returns mail sent to `joann@example.com`.
- The hybrid subject boost now needs a whole word or phrase. Searching for "a" no longer boosts a subject such as "Forecast".
- Searching Messages in the Web UI with a Person or Domain filter now finds that person's or domain's older messages. Before, the filter applied only after the search had limited its candidates.
