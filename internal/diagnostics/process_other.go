//go:build !unix

package diagnostics

// runtime/metrics CPU classes do not measure OS process CPU time.
func processCPUTimeUS() counter { return counter{} }
