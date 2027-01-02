### Bug fixes

- **Prevent crashes on older x86-64 CPUs.** On x86-64 CPUs without AVX2/x86-64-v3, msgvault no longer dies with an unexplained illegal instruction: Windows builds and Linux source or Docker builds now print the missing CPU features and exit, and other builds skip DuckDB's x86-64-v3 SQLite scanner extension and use the built-in SQLite path instead.
