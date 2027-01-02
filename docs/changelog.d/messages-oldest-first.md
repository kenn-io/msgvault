### New features

- **Sort Messages oldest first.** In the Web UI, click the **Time** header, pick **Oldest first** from **Sort**, or press `r`; Back, Forward, shared links, and Saved Views preserve the order. `POST /api/v1/explore` and Saved Views accept `{"field": "occurred_at", "direction": "asc"}` (semantic and hybrid searches still rank by relevance).
