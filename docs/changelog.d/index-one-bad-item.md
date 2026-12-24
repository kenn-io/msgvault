### Bug fixes

- One message or image that the embedding provider cannot handle no longer stops
  search indexing. If the provider still accepts a short test text, msgvault
  leaves out the item and goes on. If it does not, indexing stops and nothing is
  left out, as before.
