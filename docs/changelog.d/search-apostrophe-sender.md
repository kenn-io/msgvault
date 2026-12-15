### Bug fixes

- Search keeps apostrophes inside words and filter values literal, so `from:O'Neil` matches the same messages as `from:"O'Neil"` without widening the query to body terms.
