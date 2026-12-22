package diagnostics

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"
)

// Sample reports interval averages and instantaneous memory gauges. Missing
// counters and the first interval yield zero. CPU values are percentages.
type Sample struct {
	At                 time.Time `json:"at"`
	ProcessCPU         float64   `json:"process_cpu_percent"` // relative to AvailableCores
	CoresUsed          float64   `json:"cores_used"`
	AvailableCores     float64   `json:"available_cores"`
	HostCPU            float64   `json:"host_cpu_percent"` // busy, excluding iowait and steal
	IOWait             float64   `json:"io_wait_percent"`
	Steal              float64   `json:"steal_percent"`
	GCCPU              float64   `json:"gc_cpu_percent"` // fraction of Go runtime CPU capacity
	AvailableBytes     uint64    `json:"available_bytes"`
	MemoryKnown        bool      `json:"memory_known"`
	RSSBytes           uint64    `json:"rss_bytes"`
	HeapBytes          uint64    `json:"heap_bytes"`
	Goroutines         uint64    `json:"goroutines"`
	SwapInPagesPerSec  float64   `json:"swap_in_pages_per_sec"`
	SwapOutPagesPerSec float64   `json:"swap_out_pages_per_sec"`
	ReadBytesPerSec    float64   `json:"read_bytes_per_sec"`
	WriteBytesPerSec   float64   `json:"write_bytes_per_sec"`
	AllocBytesPerSec   float64   `json:"alloc_bytes_per_sec"`
}

// A sampler belongs to one sampling loop. Its zero value is ready for use.
type sampler struct {
	prev      counters
	goMetrics [5]metrics.Sample
	root      fs.FS
	buf       []byte
}

type counter struct {
	value uint64
	ok    bool
}

func (c counter) rate(prev counter, seconds float64) float64 {
	if !c.ok || !prev.ok || c.value < prev.value || seconds <= 0 {
		return 0
	}
	return float64(c.value-prev.value) / seconds
}

type counters struct {
	at                                             time.Time
	processUS, alloc, read, write, swapIn, swapOut counter
	gc, total                                      float64
	host                                           [8]uint64
	hostOK                                         bool
}

func (s *sampler) sample(now time.Time) Sample {
	if s.goMetrics[0].Name == "" {
		for i, name := range [...]string{
			"/cpu/classes/gc/total:cpu-seconds", "/cpu/classes/total:cpu-seconds",
			"/gc/heap/allocs:bytes", "/memory/classes/heap/objects:bytes", "/sched/goroutines:goroutines",
		} {
			s.goMetrics[i].Name = name
		}
		if runtime.GOOS == "linux" && s.root == nil {
			s.root = os.DirFS("/")
		}
	}
	metrics.Read(s.goMetrics[:])
	m := s.goMetrics[:]
	cur := counters{
		at: now, gc: m[0].Value.Float64(), total: m[1].Value.Float64(),
		alloc: counter{m[2].Value.Uint64(), true},
	}
	out := Sample{
		At: now, AvailableCores: float64(runtime.NumCPU()),
		HeapBytes: m[3].Value.Uint64(), Goroutines: m[4].Value.Uint64(),
	}
	cur.processUS = processCPUTimeUS()
	if s.root != nil {
		s.linux(&out, &cur)
	}
	cur.interval(s.prev, &out)
	s.prev = cur
	return out
}

func (c *counters) interval(prev counters, out *Sample) {
	seconds := c.at.Sub(prev.at).Seconds()
	if prev.at.IsZero() || seconds <= 0 {
		return
	}
	out.CoresUsed = c.processUS.rate(prev.processUS, seconds) / 1e6
	out.ProcessCPU = 100 * out.CoresUsed / out.AvailableCores
	out.AllocBytesPerSec = c.alloc.rate(prev.alloc, seconds)
	out.ReadBytesPerSec = c.read.rate(prev.read, seconds)
	out.WriteBytesPerSec = c.write.rate(prev.write, seconds)
	out.SwapInPagesPerSec = c.swapIn.rate(prev.swapIn, seconds)
	out.SwapOutPagesPerSec = c.swapOut.rate(prev.swapOut, seconds)
	if c.total > prev.total && c.gc >= prev.gc {
		out.GCCPU = 100 * (c.gc - prev.gc) / (c.total - prev.total)
	}
	if !prev.hostOK || !c.hostOK {
		return
	}
	// user nice system idle iowait irq softirq steal. Guest ticks are
	// already included in user and nice.
	var delta [8]float64
	var total float64
	for i, ticks := range c.host {
		if ticks < prev.host[i] {
			return
		}
		delta[i] = float64(ticks - prev.host[i])
		total += delta[i]
	}
	if total > 0 {
		out.HostCPU = 100 * (delta[0] + delta[1] + delta[2] + delta[5] + delta[6]) / total
		out.IOWait = 100 * delta[4] / total
		out.Steal = 100 * delta[7] / total
	}
}

// Only the prefix of each proc file is needed. Reuse one bounded buffer
// even on machines with very large per-CPU /proc/stat tables.
func (s *sampler) read(name string) []byte {
	f, err := s.root.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	if s.buf == nil {
		s.buf = make([]byte, 16384)
	}
	n, err := io.ReadFull(f, s.buf)
	if err == io.ErrUnexpectedEOF {
		return s.buf[:n]
	}
	if err == nil {
		return s.buf[:bytes.LastIndexByte(s.buf, '\n')+1]
	}
	return nil
}

func number(b []byte) counter {
	v, err := strconv.ParseUint(string(bytes.TrimSpace(b)), 10, 64)
	return counter{v, err == nil}
}

func field(data []byte, key string) counter {
	for len(data) > 0 {
		var line []byte
		line, data, _ = bytes.Cut(data, []byte("\n"))
		if bytes.HasPrefix(line, []byte(key)) {
			value := bytes.TrimSpace(line[len(key):])
			return number(bytes.TrimSuffix(value, []byte(" kB")))
		}
	}
	return counter{}
}

func (s *sampler) linux(out *Sample, cur *counters) {
	line, _, _ := bytes.Cut(s.read("proc/stat"), []byte("\n"))
	if fields := bytes.Fields(line); len(fields) >= 9 && string(fields[0]) == "cpu" {
		cur.hostOK = true
		for i := range cur.host {
			tick := number(fields[i+1])
			cur.host[i] = tick.value
			cur.hostOK = cur.hostOK && tick.ok
		}
	}
	vm := s.read("proc/vmstat")
	cur.swapIn, cur.swapOut = field(vm, "pswpin "), field(vm, "pswpout ")
	ioData := s.read("proc/self/io")
	cur.read, cur.write = field(ioData, "read_bytes:"), field(ioData, "write_bytes:")
	if rss := field(s.read("proc/self/status"), "VmRSS:"); rss.ok {
		out.RSSBytes = rss.value * 1024
	}
	if mem := field(s.read("proc/meminfo"), "MemAvailable:"); mem.ok {
		out.AvailableBytes, out.MemoryKnown = mem.value*1024, true
	}
	s.cgroup(out)
}

func (s *sampler) cgroup(out *Sample) {
	const root = "sys/fs/cgroup"
	dir := root
	for line := range bytes.Lines(s.read("proc/self/cgroup")) {
		if rel, ok := bytes.CutPrefix(line, []byte("0::/")); ok {
			dir += strings.TrimSuffix(path.Clean("/"+string(bytes.TrimSpace(rel))), "/")
			break
		}
	}
	// Ancestors can impose tighter limits than the process's own group.
	for ; ; dir = path.Dir(dir) {
		if fields := bytes.Fields(s.read(dir + "/cpu.max")); len(fields) == 2 && string(fields[0]) != "max" {
			q, p := number(fields[0]), number(fields[1])
			if q.ok && p.ok && q.value > 0 && p.value > 0 {
				out.AvailableCores = min(out.AvailableCores, float64(q.value)/float64(p.value))
			}
		}
		if limit := bytes.TrimSpace(s.read(dir + "/memory.max")); len(limit) != 0 && string(limit) != "max" {
			maximum := number(limit)
			current := number(s.read(dir + "/memory.current"))
			if maximum.ok && current.ok {
				left := maximum.value - min(maximum.value, current.value)
				if !out.MemoryKnown || left < out.AvailableBytes {
					out.AvailableBytes, out.MemoryKnown = left, true
				}
			}
		}
		if dir == root {
			break
		}
	}
}
