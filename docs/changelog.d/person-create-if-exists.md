### New features

- Make [`msgvault person create`](usage/people.md#create-a-person), `POST /api/v1/people/create`, and MCP `create_person` retry-safe by passing `--if-exists return` (`if_exists: "return"`). When one saved person matches the supplied email or phone, msgvault returns that person unchanged with `ensure.status: matched_existing`.
