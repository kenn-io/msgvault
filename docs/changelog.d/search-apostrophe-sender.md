### Bug fixes

- Sender and recipient filters (`from:`, `to:`, `cc:`, and `bcc:`) keep apostrophes in their values, so `from:O'Neil` matches the same messages as `from:"O'Neil"` without widening the query to body terms.
