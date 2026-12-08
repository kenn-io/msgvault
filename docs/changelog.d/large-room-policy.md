### New features

- Exclude cold large chat rooms from default lexical search, analytics, SQL
  views, and message, contextual, and visual embeddings. Automatic
  classification stays opt-in through per-provider `max_participants`
  (`[beeper]`, `[slack]`, `[discord]`, `[teams]`) or
  `[[conversation_policy.overrides]]`, with
  `[conversation_policy] activity_window_days` keeping active rooms full. Cold
  rooms stay archived and readable, existing vectors for demoted rooms are
  hidden immediately and cleaned up in the background, and lexical search
  includes them with `msgvault search --include-cold` or `include:cold`.
