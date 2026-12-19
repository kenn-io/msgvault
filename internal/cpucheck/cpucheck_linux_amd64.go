//go:build cgo && !duckdb_use_lib && !duckdb_use_static_lib

package cpucheck

/*
#include <unistd.h>
#include "cpucheck.h"

// Runs from the executable's .preinit_array, which the dynamic loader runs
// before any .init_array constructor and before the Go runtime starts.
static void msgvault_cpucheck_init(int argc, char **argv, char **envp) {
	(void)argc;
	(void)argv;
	(void)envp;
	unsigned len = msgvault_cpucheck_run("\n");
	if (len == 0) {
		return;
	}
	ssize_t written = write(STDERR_FILENO, msgvault_cpucheck_msg, len);
	(void)written;
	_exit(1);
}

__attribute__((used, section(".preinit_array")))
static void (*msgvault_cpucheck_entry)(int, char **, char **) = msgvault_cpucheck_init;
*/
import "C"
