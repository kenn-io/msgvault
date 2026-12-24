### Bug fixes

- Newly imported email dated with `EST`, `EDT`, `CST`, `CDT`, `MST`, `MDT`, `PST`, or `PDT` now keeps the right time. Previously, it was stored four to eight hours early, so date searches could miss it and threads could show it out of order. Mail already in an archive keeps its old time.
