package diagnostics

import (
	"testing"
	"testing/fstest"
	"time"
)

func TestSamplerZeroValue(t *testing.T) {
	var s sampler
	now := time.Now()
	first := s.sample(now)
	if first.At != now || first.AvailableCores <= 0 || first.Goroutines == 0 ||
		first.ProcessCPU != 0 || first.HostCPU != 0 || first.AllocBytesPerSec != 0 || first.GCCPU != 0 {
		t.Fatalf("first sample: %+v", first)
	}
}

func samplerFiles() fstest.MapFS {
	return fstest.MapFS{
		"proc/stat":                                {Data: []byte("cpu  1 2 3 4 5 6 7 8 9 10\ncpu0 1 2 3\n")},
		"proc/vmstat":                              {Data: []byte("pswpin 10\npswpout 20\n")},
		"proc/self/io":                             {Data: []byte("read_bytes: 100\nwrite_bytes: 200\n")},
		"proc/self/status":                         {Data: []byte("VmRSS:\t  42 kB\n")},
		"proc/meminfo":                             {Data: []byte("MemAvailable: 100 kB\n")},
		"proc/self/cgroup":                         {Data: []byte("0::/group/child\n")},
		"sys/fs/cgroup/group/child/cpu.max":        {Data: []byte("max 100000\n")},
		"sys/fs/cgroup/group/cpu.max":              {Data: []byte("50000 100000\n")},
		"sys/fs/cgroup/group/child/memory.max":     {Data: []byte("200000\n")},
		"sys/fs/cgroup/group/child/memory.current": {Data: []byte("1000\n")},
		"sys/fs/cgroup/group/memory.max":           {Data: []byte("50000\n")},
		"sys/fs/cgroup/group/memory.current":       {Data: []byte("45000\n")},
	}
}

func TestSamplerLinux(t *testing.T) {
	files := samplerFiles()
	s := sampler{root: files}
	now := time.Now()
	first := s.sample(now)
	if first.AvailableCores != .5 || !first.MemoryKnown || first.AvailableBytes != 5000 ||
		first.RSSBytes != 42*1024 || first.ReadBytesPerSec != 0 || first.SwapInPagesPerSec != 0 {
		t.Fatalf("gauges: %+v", first)
	}
	files["proc/stat"].Data = []byte("cpu 21 7 13 44 15 8 10 18 99 100\n")
	files["proc/vmstat"].Data = []byte("pswpin 14\npswpout 26\n")
	files["proc/self/io"].Data = []byte("read_bytes: 300\nwrite_bytes: 600\n")
	files["sys/fs/cgroup/group/memory.max"].Data = []byte("max\n")
	second := s.sample(now.Add(2 * time.Second))
	if second.HostCPU != 40 || second.IOWait != 10 || second.Steal != 10 ||
		second.ReadBytesPerSec != 100 || second.WriteBytesPerSec != 200 ||
		second.SwapInPagesPerSec != 2 || second.SwapOutPagesPerSec != 3 ||
		second.AvailableBytes != 100*1024 {
		t.Fatalf("interval: %+v", second)
	}
	files["sys/fs/cgroup/group/memory.max"].Data = []byte("1\n")
	if got := s.sample(now.Add(3 * time.Second)); !got.MemoryKnown || got.AvailableBytes != 0 {
		t.Fatalf("over limit: %+v", got)
	}
}

func TestSamplerMissingCounters(t *testing.T) {
	s := sampler{root: fstest.MapFS{"proc/stat": {Data: []byte("cpu ?\n")}}}
	now := time.Now()
	if got := s.sample(now); got.MemoryKnown || got.AvailableBytes != 0 {
		t.Fatalf("unknown memory: %+v", got)
	}
	s.root = samplerFiles()
	if got := s.sample(now.Add(time.Second)); got.HostCPU != 0 || got.ReadBytesPerSec != 0 || got.SwapOutPagesPerSec != 0 {
		t.Fatalf("missing baseline: %+v", got)
	}
}

func TestSamplerInterval(t *testing.T) {
	prev := counters{at: time.Now(), processUS: counter{100, true}, gc: 1, total: 10, read: counter{20, true}}
	cur := counters{at: prev.at.Add(2 * time.Second), processUS: counter{500100, true}, gc: 2, total: 14, read: counter{1, true}}
	out := Sample{AvailableCores: .5}
	cur.interval(prev, &out)
	if out.CoresUsed != .25 || out.ProcessCPU != 50 || out.GCCPU != 25 || out.ReadBytesPerSec != 0 {
		t.Fatalf("CPU and reset: %+v", out)
	}
	out = Sample{}
	cur.at = prev.at
	cur.interval(prev, &out)
	if out != (Sample{}) {
		t.Fatalf("zero interval: %+v", out)
	}
}

func BenchmarkSampler(b *testing.B) {
	var s sampler
	b.ReportAllocs()
	for b.Loop() {
		s.sample(time.Now())
	}
}

func BenchmarkSamplerProc(b *testing.B) {
	s := sampler{root: samplerFiles()}
	b.ReportAllocs()
	for b.Loop() {
		s.sample(time.Now())
	}
}
