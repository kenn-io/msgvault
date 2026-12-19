// Shared CPU feature check for the platform startup hooks in this package.
// It runs before the C runtime has finished starting, so it must not call
// into libc beyond what the hooks do themselves.

#ifndef MSGVAULT_CPUCHECK_H
#define MSGVAULT_CPUCHECK_H

#include <cpuid.h>

// The prebuilt go.duckdb.org libraries for Windows and Linux use these
// without a runtime check. Their C++ static constructors already run AVX
// instructions, so a missing feature kills the process before any output.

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

// Fills msgvault_cpucheck_msg and returns its length when the CPU lacks a
// required feature, or returns 0 when it has them all.
static unsigned msgvault_cpucheck_run(const char *newline) {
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
	msgvault_cpucheck_append(".");
	msgvault_cpucheck_append(newline);
	return msgvault_cpucheck_len;
}

#endif
