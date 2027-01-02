### Bug fixes

- Google Voice import now keeps line breaks inside formatting such as links or
  spans, so `Gate 1<br>2 tickets` is no longer imported as `Gate 12 tickets`.
  Messages already imported stay joined until you run `msgvault import gvoice`
  on the Takeout again, which corrects them in place without adding copies.
