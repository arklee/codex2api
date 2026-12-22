package diagnostics

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTrigger(t *testing.T) {
	for reason, p := range map[string]point{
		"host_cpu":              {Sample: Sample{HostCPU: 85}},
		"process_cpu":           {Sample: Sample{ProcessCPU: 75}},
		"low_memory":            {Sample: Sample{MemoryKnown: true, AvailableBytes: 0}},
		"busy_core_and_latency": {Sample: Sample{CoresUsed: 1}, Slow: 1},
	} {
		t.Run(reason, func(t *testing.T) {
			var d detector
			now := time.Now()
			for j, want := range []string{"", "", "", "", "", reason, "", "", ""} {
				v := p
				if j == 2 {
					v = point{Sample: Sample{IOWait: 95, Steal: 5, CoresUsed: 1}}
				}
				v.At = now.Add(time.Duration(j) * interval)
				if got := d.trigger(v); got != want {
					t.Fatalf("sample %d: got %q, want %q", j, got, want)
				}
			}
			p.At = now.Add(cooldown + time.Minute)
			d.trigger(p)
			p.At = p.At.Add(interval)
			d.trigger(p)
			p.At = p.At.Add(interval)
			if d.trigger(p) != reason {
				t.Fatal("did not rearm")
			}
		})
	}
}

func TestStartOptInAndStop(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces")
	t.Setenv("CODEX_DIAGNOSTICS_DIR", dir)
	t.Setenv("CODEX_DIAGNOSTICS_ENABLED", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	Start(ctx, nil)()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("disabled recorder touched disk")
	}
	t.Setenv("CODEX_DIAGNOSTICS_ENABLED", "true")
	wait := Start(ctx, func() Workload { return Workload{} })
	ObserveUsage(true, 502, 5000)
	counts := current.Load()
	if counts == nil || counts.attempts.Load() != 1 || counts.ws.Load() != 1 || counts.failures.Load() != 1 || counts.slow.Load() != 1 {
		t.Fatal("missing usage")
	}
	cancel()
	wait()
	if current.Load() != nil {
		t.Fatal("recorder still installed")
	}
}

func TestIncidentFiles(t *testing.T) {
	dir := t.TempDir()
	s := testStorage(t, dir, 20<<20)
	now := time.Now()
	p := point{Sample: Sample{At: now, MemoryKnown: true, AvailableBytes: 100 << 20}}
	i := testIncident(t, s, now)
	c := begin(i, "low_memory", []point{p})
	c.finish()
	if _, err := os.Stat(filepath.Join(dir, i.prefix+"cpu.pprof")); !os.IsNotExist(err) {
		t.Fatal("critical memory should skip profiles")
	}

	p.AvailableBytes = 2 << 30
	i = testIncident(t, s, now.Add(cooldown))
	c = begin(i, "process_cpu", []point{p})
	if c.cpu == nil {
		t.Fatal("CPU profiler not started")
	}
	c.stopCPU()
	c.details(p)
	c.after = []point{p}
	c.finish()
	for _, name := range []string{"summary.json", "after.json"} {
		b, err := os.ReadFile(filepath.Join(dir, i.prefix+name))
		if err != nil || !json.Valid(b) {
			t.Fatalf("%s: invalid summary: %v", name, err)
		}
	}
	for _, name := range []string{"cpu.pprof", "heap.pprof", "goroutine.pprof"} {
		f, err := os.Open(filepath.Join(dir, i.prefix+name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		g, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, g)
		g.Close()
		if err != nil || n == 0 {
			t.Fatalf("%s: invalid profile: %v", name, err)
		}
	}
}

func BenchmarkObserveUsage(b *testing.B) {
	for _, mode := range []string{"off", "on"} {
		b.Run(mode, func(b *testing.B) {
			if mode == "on" {
				current.Store(&traffic{})
				defer current.Store(nil)
			}
			b.ReportAllocs()
			for b.Loop() {
				ObserveUsage(true, 200, 300)
			}
		})
	}
}
