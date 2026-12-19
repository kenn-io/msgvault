//go:build cgo && !duckdb_use_lib && !duckdb_use_static_lib

package cpucheck

/*
#include <windows.h>
#include "cpucheck.h"

// Runs from MinGW's .CRT$XI initializer table, before C++ constructors and
// the Go runtime. Only kernel32 calls are safe here.
static int __cdecl msgvault_cpucheck_init(void) {
	unsigned len = msgvault_cpucheck_run("\r\n");
	if (len == 0) {
		return 0;
	}
	DWORD written;
	WriteFile(GetStdHandle(STD_ERROR_HANDLE), msgvault_cpucheck_msg, len, &written, NULL);
	ExitProcess(1);
	return 1;
}

__attribute__((used, section(".CRT$XIU")))
static int(__cdecl *msgvault_cpucheck_entry)(void) = msgvault_cpucheck_init;
*/
import "C"
