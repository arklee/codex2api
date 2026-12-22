//go:build unix

package diagnostics

import "syscall"

func processCPUTimeUS() counter {
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) != nil {
		return counter{}
	}
	return counter{uint64(usage.Utime.Nano()/1000 + usage.Stime.Nano()/1000), true}
}
