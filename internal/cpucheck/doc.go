// Package cpucheck stops msgvault on x86-64 CPUs that lack the instructions
// the bundled DuckDB library uses unconditionally.
//
// The prebuilt Windows DuckDB library runs AVX code from C++ static
// constructors, before the Go runtime starts, so a Go check would run too
// late. On Windows the check runs from the C runtime's initializer table
// instead, which MinGW runs before C++ constructors. Importing the package
// is enough; it has no Go API.
package cpucheck
