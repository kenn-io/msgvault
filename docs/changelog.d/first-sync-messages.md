### Bug fixes

- **Messages** now shows saved mail during and right after your first sync,
  including when you filter by account or scroll past the first page. Before, it
  could stay empty until the analytics cache was built and you reloaded the page.
  An empty list left open now fills in by itself, and it no longer tells you to
  clear filters you never set. Bulk actions on selected rows and per-row match
  counts still don't work until the cache is built.
