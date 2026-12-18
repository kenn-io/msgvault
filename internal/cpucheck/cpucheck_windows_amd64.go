//go:build cgo

package cpucheck

/*
#include <cpuid.h>
#include <windows.h>

// The prebuilt DuckDB v2.0.1 MinGW library uses these unconditionally.
// Its C++ static constructors already execute AVX instructions, so a
// missing feature crashes the process with STATUS_ILLEGAL_INSTRUCTION
// before any output.

static char msgvault_cpucheck_msg[256];
static unsigned msgvault_cpucheck_len;

static void msgvault_cpucheck_append(const char *s) {
	while (*s != '\0' && msgvault_cpucheck_len < sizeof(msgvault_cpucheck_msg) - 1) {
		msgvault_cpucheck_msg[msgvault_cpucheck_len++] = *s++;
	}
}

static void msgvault_cpucheck_require(int ok, const char *name, int *missing) {
	if (ok) {
		return;
	}
	msgvault_cpucheck_append(*missing ? ", " : " ");
	msgvault_cpucheck_append(name);
	*missing = 1;
}

// Runs from MinGW's .CRT$XI initializer table, before C++ constructors and
// the Go runtime. Only kernel32 calls are safe here.
static int __cdecl msgvault_cpucheck(void) {
	unsigned eax = 0, ebx = 0, ecx = 0, edx = 0;
	unsigned ecx1 = 0, ebx7 = 0, ecx81 = 0;
	unsigned max = __get_cpuid_max(0, 0);
	int avx_os = 0;
	int missing = 0;

	if (max >= 1) {
		__cpuid(1, eax, ebx, ecx, edx);
		ecx1 = ecx;
	}
	if (max >= 7) {
		__cpuid_count(7, 0, eax, ebx, ecx, edx);
		ebx7 = ebx;
	}
	if (__get_cpuid_max(0x80000000, 0) >= 0x80000001) {
		__cpuid(0x80000001, eax, ebx, ecx, edx);
		ecx81 = ecx;
	}
	if (ecx1 & bit_OSXSAVE) {
		unsigned lo, hi;
		__asm__ volatile("xgetbv" : "=a"(lo), "=d"(hi) : "c"(0));
		// XCR0 bits 1 and 2: the OS saves SSE and AVX register state.
		avx_os = (lo & 6) == 6;
	}

	msgvault_cpucheck_append("msgvault: this CPU is not supported. Missing:");
	if ((ecx1 & bit_AVX) && !avx_os) {
		msgvault_cpucheck_require(0, "AVX (disabled by the operating system)", &missing);
	} else {
		msgvault_cpucheck_require(ecx1 & bit_AVX, "AVX", &missing);
	}
	msgvault_cpucheck_require(ebx7 & bit_AVX2, "AVX2", &missing);
	msgvault_cpucheck_require(ecx1 & bit_FMA, "FMA", &missing);
	msgvault_cpucheck_require(ebx7 & bit_BMI, "BMI1", &missing);
	msgvault_cpucheck_require(ebx7 & bit_BMI2, "BMI2", &missing);
	msgvault_cpucheck_require(ecx81 & bit_LZCNT, "LZCNT", &missing);
	msgvault_cpucheck_require(ecx1 & bit_MOVBE, "MOVBE", &missing);
	if (!missing) {
		return 0;
	}
	msgvault_cpucheck_append(".\r\n");

	DWORD written;
	WriteFile(GetStdHandle(STD_ERROR_HANDLE), msgvault_cpucheck_msg,
		msgvault_cpucheck_len, &written, NULL);
	ExitProcess(1);
	return 1;
}

__attribute__((used, section(".CRT$XIU")))
static int(__cdecl *msgvault_cpucheck_entry)(void) = msgvault_cpucheck;
*/
import "C"
