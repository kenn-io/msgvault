### Bug fixes

- `msgvault multimodal build` and `resume` no longer stall when an attachment
  is archived first without its content and receives its bytes later, such as
  from a deferred media download.
