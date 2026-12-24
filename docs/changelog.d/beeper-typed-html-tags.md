### Bug fixes

- Beeper messages that mention an HTML tag, such as `put it inside a <div>`, or compare values, as in `a <b and c> d`, now keep every word. To update messages already archived, run `msgvault repair-derived --source-type beeper`.
