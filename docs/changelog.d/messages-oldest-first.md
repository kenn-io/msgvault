### New features

- Messages can list [oldest first](web-ui.md). Click the **Time** column
  header, choose **Oldest first** from **Sort**, or press `r`. From the
  keyboard, `↑` from the first row reaches the column headers, and `Enter` on
  **Time** flips the order. Back, Forward, shared links, and Saved Views keep
  the order. `POST /api/v1/explore` and
  Saved Views accept `{"field": "occurred_at", "direction": "asc"}`. Semantic
  and hybrid search still rank by relevance.
