### Bug fixes

- On x86-64 CPUs without AVX2, msgvault no longer dies with an illegal-instruction error and no output. Windows builds, and Linux builds from source or the Dockerfile, link a DuckDB library that needs AVX, AVX2, FMA, BMI1, BMI2, LZCNT, and MOVBE; on such CPUs they now print which features are missing and exit. Other builds no longer load DuckDB's downloaded SQLite scanner extension on such CPUs, because it needs the same instructions, and use the built-in SQLite path instead.
