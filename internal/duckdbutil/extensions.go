package duckdbutil

import (
	"runtime"

	"golang.org/x/sys/cpu"
)

// DownloadedExtensionsSupported reports whether this CPU can run the
// extensions DuckDB downloads at runtime, such as sqlite_scanner.
//
// DuckDB 2.0 builds those extensions for x86-64-v3 with no runtime CPU check.
// On an older x86-64 CPU, the first such instruction kills the process with
// SIGILL, so callers must use their fallback instead of loading one. The
// statically linked Linux and macOS DuckDB libraries do not need these
// features.
func DownloadedExtensionsSupported() bool {
	if runtime.GOARCH != "amd64" {
		return true
	}
	x := cpu.X86
	// HasAVX and HasAVX2 also require the OS to save YMM register state.
	return x.HasAVX && x.HasAVX2 && x.HasBMI1 && x.HasBMI2 && x.HasFMA &&
		x.HasLZCNT && x.HasMOVBE
}
