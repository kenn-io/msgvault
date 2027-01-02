### Bug fixes

- A mail, Circleback or Plaud server that stops answering no longer holds up all
  other scheduled syncs. Mail sync gives up after 10 minutes without any data,
  and Circleback and Plaud after 2 minutes per request. Canceling a mail sync now
  also works while it waits for the server.
