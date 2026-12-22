//go:build darwin && cgo

package main

/*
#include <libproc.h>
#include <sys/resource.h>

static long long phys_footprint(int pid) {
	struct rusage_info_v2 ri;
	if (proc_pid_rusage(pid, RUSAGE_INFO_V2, (rusage_info_t *)&ri) != 0) {
		return -1;
	}
	return (long long)ri.ri_phys_footprint;
}
*/
import "C"

// footprintKB returns the physical footprint of pid in KiB, or -1 if it
// cannot be read. It is the figure Activity Monitor shows as "Memory" and
// `/usr/bin/time -l` reports as "peak memory footprint": the process's own
// dirty memory, including pages the kernel has compressed or swapped out.
func footprintKB(pid int) int64 {
	b := int64(C.phys_footprint(C.int(pid)))
	if b < 0 {
		return -1
	}
	return b / 1024
}
