package main

import (
	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/diagnostics"
	"github.com/codex2api/proxy"
	"github.com/codex2api/security"
)

// Only read in-process counters. Never query SQLite or enumerate requests.
func diagnosticWorkload(store *auth.Store, db *database.DB) diagnostics.Workload {
	ram := security.GetRequestMemorySnapshot()
	sql := db.Stats()
	cache := proxy.GetResponseCacheStats()
	writer := proxy.GetResponseCacheWriterSnapshot()
	out := diagnostics.Workload{
		RequestBytes: ram.UsedBytes, Rejected: ram.Rejections,
		DBInUse: sql.InUse, DBWaitNS: sql.WaitDuration.Nanoseconds(), DBWaits: sql.WaitCount,
		CacheBytes: cache.Bytes, CacheHits: cache.Hits, CacheMisses: cache.Misses,
		CacheWrites: writer.ActiveWrites, CacheWaiting: writer.WaitingWrites,
		CacheWriteBytes: writer.InflightLogicalBytes, CacheWriteFailures: cache.BackendWriteFailures,
	}
	for _, a := range store.Accounts() {
		if a != nil {
			active := a.GetActiveRequests()
			out.ActiveRequests += active
			out.BusiestAccount = max(out.BusiestAccount, active)
		}
	}
	return out
}
