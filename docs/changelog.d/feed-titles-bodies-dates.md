### Bug fixes

- New feed items are easier to read and search. HTML in Atom titles becomes plain text, so `It&#8217;s here &amp; now` is archived as `It’s here & now`. Items with no content or summary, such as YouTube videos, use their media description as the body. Dates that abbreviate September as `Sept` are read correctly, and sync logs a warning when it cannot read a new item's date. Items already in the archive do not change.
- Feed sync no longer skips new items when a feed's URL starts redirecting to a different document.
