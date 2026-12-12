### New features

- Add per-person and per-address contact delivery policies (`draft_only` default, explicit `send_allowed` approval with optimistic revision checks and audit trail) and send admission enforcement (`WithDeliveryAdmissionContext` / `ExecuteDeliveryContext`), exposed via `msgvault person {read,set,clear}-delivery-policy`, owner-only `/api/v1/people/delivery-policy/{read,write}` routes, and opt-in MCP tools (`--allow-delivery-policy-writes`).
