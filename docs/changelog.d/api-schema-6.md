### Upgrade notes

- The API schema moves to 6.0.0, so a `msgvault` CLI and a server from before this release refuse to work with ones from after it. Upgrade both together. API clients that run SQL queries must read decimal values as JSON numbers instead of objects with `Width`, `Scale`, and `Value`.
