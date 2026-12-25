---
last_edited: 2026-12-23
---

# SQLite Vec1 provenance

- Project: SQLite Vec1
- Version: 0.7
- Upstream check-in: `1965bb9e53c83a85c36fe9f911c832183a11cf50845c1dbf9f2270d5a2d38668`
- Source: `https://sqlite.org/vec1/raw/vec1.c?ci=1965bb9e53c83a85c36fe9f911c832183a11cf50845c1dbf9f2270d5a2d38668`
- Retrieved: 2026-09-15
- Upstream `vec1.c` SHA-256: `b4bc039d0b5ecb5d7749f95b9fdc2a8224228aacf59518bb3e37afa6535d7662`
- Vendored `vec1.c` SHA-256: `2e4c11b8c65cd9e5922e5b27dd4a1b72ce9c16e989d9764de9817deba3c5f0e1`

The upstream source dedicates itself to the public domain. It is vendored so
tagged msgvault builds do not require a separately installed Vec1 shared
library.

`sqlite3.h` is copied unchanged from `github.com/mattn/go-sqlite3` v1.14.50,
the version pinned by this module. It declares SQLite 3.53.4 and has SHA-256
`4e7d1523cf95991f7e4c08c576e2232e063da6f10067e5c03c9bf9f904b1cf5f`.
Keeping the matching header beside Vec1 lets cgo compile against the SQLite
amalgamation already linked by go-sqlite3 instead of introducing a second
system SQLite library.

## Local changes

The vendored `vec1.c` is the upstream file plus one backport and the msgvault
changes below:

- SQLite check-in
  [`b7defd99b3b4438b250ee9489036f1048e698ef9`](https://github.com/sqlite/sqlite/commit/b7defd99b3b4438b250ee9489036f1048e698ef9)
  (Fossil `e2af533c281989c751fa4a15e8a5ebafa9cad5efadfd37a2407c89e397b3ddf2`,
  2026-10-19), "Fix a vec1 problem with querying a table within the same
  transaction as writing it in some configurations". It applies all of the
  `ext/vec1/vec1.c` changes of that check-in: `vec1FinishWriter` clears
  `pWriter` before it flushes the writer, and a KNN query flushes pending
  writes before it runs. `vec1FilterMethod` moves below `vec1FinishWriter` so
  that it can call it.

Without the backport, SQLite 3.54.1 overflows the C stack on a write to a
trained table. The flush steps a `REPLACE INTO %_idx` statement. That
statement opens a statement savepoint, and SQLite calls the table's
`xSavepoint` again, which flushes the same writer again without end.

Drop the backport when the vendored file is updated to an upstream Vec1
check-in that contains the fix.

These changes are not from upstream. Check whether they are still needed when
you update the file:

- `vec1TrainStep` refuses a vector with a squared norm above 1e30. The distance
  between larger vectors can overflow a `float`. `vec1PqBestMatchN` then
  returned -1 as the index of the closest centroid, and `vec1KMeansWork` wrote
  before its arrays. The function now starts with index 0, as
  `vec1PqBestMatch` does.
- `vec1DecodeModel` refuses a model with the binary quantizer flag but no
  codebooks, and one with the residual flag but no buckets. Without codebooks,
  `vec1EncodeVectorBit` wrote past its buffer without end.
- The functions and the virtual table are not marked as innocuous. A connection
  with `PRAGMA trusted_schema = OFF` then refuses views that use them, which is
  how the importers open the SQLite files of other programs.
