### Improvements

- People, Domains, and domain pages load faster on large archives when the machine has memory free: unless `analytics.query_memory_limit` is set, daemon analytics queries now get a quarter of available memory (512 MB to 16 GiB) instead of a fixed 512 MB.
