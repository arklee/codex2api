// Package diagnostics records short, local performance traces on sustained
// pressure. It does not register HTTP handlers or retain request contents.
package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"sync/atomic"
	"time"
)

const (
	interval    = 5 * time.Second
	cooldown    = 15 * time.Minute
	profileTime = 20 * time.Second
)

// Workload contains only aggregate numeric gauges and cumulative counters.
type Workload struct {
	ActiveRequests     int64  `json:"active_requests"`
	BusiestAccount     int64  `json:"busiest_account_requests"`
	RequestBytes       int64  `json:"reserved_request_bytes"`
	Rejected           uint64 `json:"memory_rejections"`
	DBInUse            int    `json:"db_in_use"`
	DBWaitNS           int64  `json:"db_wait_ns"`
	DBWaits            int64  `json:"db_waits"`
	CacheBytes         int64  `json:"cache_bytes"`
	CacheHits          uint64 `json:"cache_hits"`
	CacheMisses        uint64 `json:"cache_misses"`
	CacheWrites        int    `json:"cache_writes"`
	CacheWaiting       int    `json:"cache_waiting"`
	CacheWriteBytes    int64  `json:"cache_write_bytes"`
	CacheWriteFailures uint64 `json:"cache_write_failures"`
}

type traffic struct {
	attempts, ws, failures, slow atomic.Uint64
}

var current atomic.Pointer[traffic]

// ObserveUsage counts attempts, not connections or distinct users. No request
// object, ID, label or body crosses the diagnostics boundary.
func ObserveUsage(ws bool, status, firstTokenMS int) {
	t := current.Load()
	if t == nil {
		return
	}
	t.attempts.Add(1)
	if ws {
		t.ws.Add(1)
	}
	if status >= 500 {
		t.failures.Add(1)
	}
	if firstTokenMS >= 5000 {
		t.slow.Add(1)
	}
}

type point struct {
	Sample
	Workload
	Attempts uint64 `json:"interval_attempts"`
	WS       uint64 `json:"interval_ws_attempts"`
	Failures uint64 `json:"interval_5xx"`
	Slow     uint64 `json:"interval_first_token_ge_5s"`
}

type detector struct {
	next   time.Time
	streak [4]int
}

func (d *detector) trigger(p point) string {
	if p.At.Before(d.next) {
		return ""
	}
	conditions := [...]bool{
		p.ProcessCPU >= 75,
		p.CoresUsed >= .9 && p.Slow > 0,
		p.MemoryKnown && p.AvailableBytes < 500<<20,
		p.HostCPU >= 85,
	}
	for j, yes := range conditions {
		if !yes {
			d.streak[j] = 0
			continue
		}
		d.streak[j]++
		if d.streak[j] >= 3 {
			*d = detector{next: p.At.Add(cooldown)}
			return [...]string{"process_cpu", "busy_core_and_latency", "low_memory", "host_cpu"}[j]
		}
	}
	return ""
}

// Start returns a shutdown wait function. Initialization failure must not
// prevent the API server from starting.
func Start(ctx context.Context, workload func() Workload) func() {
	noop := func() {}
	enabled, _ := strconv.ParseBool(os.Getenv("CODEX_DIAGNOSTICS_ENABLED"))
	if !enabled {
		return noop
	}
	dir := os.Getenv("CODEX_DIAGNOSTICS_DIR")
	if dir == "" {
		dir = "/data/diagnostics"
	}
	store, err := newStorage(dir, 200<<20, 7*24*time.Hour)
	if err != nil {
		log.Printf("[diagnostics] disabled: %v", err)
		return noop
	}
	t := new(traffic)
	if !current.CompareAndSwap(nil, t) {
		store.root.Close()
		return noop
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer store.root.Close()
		defer current.Store(nil)
		run(ctx, store, t, workload)
	}()
	return func() { <-done }
}

func run(ctx context.Context, store *storage, t *traffic, workload func() Workload) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var s sampler
	var d detector
	var history [5 * time.Minute / interval]point
	var n int
	var active *capture
	var pruneAt time.Time
	s.sample(time.Now())
	for {
		select {
		case <-ctx.Done():
			if active != nil {
				active.finish()
			}
			return
		case <-tick.C:
		}
		now := time.Now()
		p := point{Sample: s.sample(now), Workload: workload(),
			Attempts: t.attempts.Swap(0), WS: t.ws.Swap(0), Failures: t.failures.Swap(0), Slow: t.slow.Swap(0)}
		history[n%len(history)] = p
		n++
		if active != nil {
			active.after = append(active.after, p)
			if active.cpu != nil && (now.Sub(active.start) >= profileTime || !allowCPU(p)) {
				active.stopCPU()
				active.details(p)
			}
			if now.Sub(active.start) >= 2*time.Minute {
				active.finish()
				active = nil
			}
			continue
		}
		if !now.Before(pruneAt) {
			if err := store.prune(now); err != nil {
				log.Printf("[diagnostics] cleanup: %v", err)
			}
			pruneAt = now.Add(time.Hour)
		}
		reason := d.trigger(p)
		if reason == "" {
			continue
		}
		i, err := store.create(now)
		if err != nil {
			log.Printf("[diagnostics] create: %v", err)
			continue
		}
		before := make([]point, 0, len(history))
		for k := max(0, n-len(history)); k < n; k++ {
			before = append(before, history[k%len(history)])
		}
		active = begin(i, reason, before)
	}
}

type capture struct {
	*incident
	start time.Time
	cpu   io.WriteCloser
	after []point
}

func allowCPU(p point) bool {
	return !p.MemoryKnown || p.AvailableBytes >= 200<<20
}

func begin(i *incident, reason string, before []point) *capture {
	p := before[len(before)-1]
	c := &capture{incident: i, start: p.At}
	log.Printf("[diagnostics] %s: %s", reason, i.prefix)
	c.write("summary.json", func(w io.Writer) error {
		return json.NewEncoder(w).Encode(struct {
			Reason string  `json:"reason"`
			Before []point `json:"before"`
		}{reason, before})
	})
	if allowCPU(p) {
		f, err := i.open("cpu.pprof")
		if err == nil {
			if err = pprof.StartCPUProfile(f); err == nil {
				c.cpu = f
				return c
			}
			f.Close()
		}
		log.Printf("[diagnostics] cpu: %v", err)
	}
	return c
}

func (c *capture) write(name string, fn func(io.Writer) error) {
	f, err := c.open(name)
	if err == nil {
		err = errors.Join(fn(f), f.Close())
	}
	if err != nil {
		log.Printf("[diagnostics] %s: %v", name, err)
	}
}

func (c *capture) stopCPU() {
	if c.cpu != nil {
		pprof.StopCPUProfile()
		if err := c.cpu.Close(); err != nil {
			log.Printf("[diagnostics] cpu: %v", err)
		}
		c.cpu = nil
	}
}

func (c *capture) details(p point) {
	if p.MemoryKnown && p.AvailableBytes < 500<<20 {
		return
	}
	c.write("heap.pprof", pprof.WriteHeapProfile)
	// Avoid a large stack snapshot during a goroutine storm.
	if (!p.MemoryKnown || p.AvailableBytes >= 1<<30) && runtime.NumGoroutine() < 10000 {
		c.write("goroutine.pprof", func(w io.Writer) error { return pprof.Lookup("goroutine").WriteTo(w, 0) })
	}
}

func (c *capture) finish() {
	c.stopCPU()
	c.write("after.json", func(w io.Writer) error { return json.NewEncoder(w).Encode(c.after) })
}
