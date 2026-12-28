### Bug fixes

- Refuse a feed whose elements are nested more than 1,000 deep. Reading one could
  stop the daemon.
- Limit how much a feed sync can grow by making its links absolute, and refuse a
  feed that redirects to an extremely long address.
- Keep the Web UI responsive on mail with many unclosed comments in its inline
  styles, and on groups with a message dated thousands of years ahead.
