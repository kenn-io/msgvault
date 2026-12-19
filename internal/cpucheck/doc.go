// Package cpucheck stops msgvault on x86-64 CPUs that lack the instructions
// the prebuilt go.duckdb.org libraries use unconditionally.
//
// Those libraries run AVX code from C++ static constructors, before the Go
// runtime starts, so a Go check would run too late. The check runs from an
// earlier startup hook instead: MinGW's C initializer table on Windows and
// the executable's .preinit_array on Linux. Builds that link another DuckDB
// library (the duckdb_use_lib and duckdb_use_static_lib tags) skip it.
// Importing the package is enough; it has no Go API.
package cpucheck
