### Improvements

- MCP requests over HTTP no longer prepare every tool again each time, which
  saves several milliseconds and most of the memory of each request.
