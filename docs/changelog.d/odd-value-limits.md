### Bug fixes

- Keep one extreme value from outside from using up the disk, memory, or hours of
  work. This covers very long attachment and contact names, a message with
  thousands of recording links, and numbers such as `1e-999999` in MCP attribute
  tools. Long names can still be found by exact words and prefixes.
- Ignore a far-future date on a Matrix message. One such date made every later
  analytics cache build fail.
