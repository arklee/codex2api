package diagnostics

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testStorage(t *testing.T, dir string, limit int64) *storage {
	t.Helper()
	s, err := newStorage(dir, limit, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.root.Close() })
	return s
}

func testIncident(t *testing.T, s *storage, now time.Time) *incident {
	t.Helper()
	i, err := s.create(now)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func writeArtifact(t *testing.T, i *incident, name string, size, want int) {
	t.Helper()
	w, err := i.open(name)
	if err != nil {
		t.Fatal(err)
	}
	n, err := w.Write(make([]byte, size))
	if n != want || (err != nil) != (size > want) {
		t.Errorf("%s: wrote %d, %v; want %d", name, n, err, want)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStorageQuota(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "diagnostics")
	s := testStorage(t, dir, (1<<20)+10)
	now := time.Now()
	i := testIncident(t, s, now)
	writeArtifact(t, i, "cpu.pprof", 7, 7)
	writeArtifact(t, i, "heap.pprof", 6, 3)
	writeArtifact(t, i, "goroutine.pprof", 1, 0)
	writeArtifact(t, i, "summary.json", jsonReserve+1, jsonReserve)
	writeArtifact(t, i, "after.json", jsonReserve, jsonReserve)
	for path, mode := range map[string]os.FileMode{dir: 0700, filepath.Join(dir, i.prefix+"summary.json"): 0600} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s: want mode %o, got %v, %v", path, mode, info, err)
		}
	}
	for _, name := range []string{"../summary.json", "other", "cpu.pprof"} {
		if _, err := i.open(name); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	next := testIncident(t, s, now.Add(time.Minute))
	writeArtifact(t, next, "cpu.pprof", 10, 10)
	if _, err := s.root.Stat(i.prefix + "after.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old incident not evicted: %v", err)
	}
}

func TestStorageRollingBudget(t *testing.T) {
	s := testStorage(t, t.TempDir(), (1<<20)+100)
	now := time.Now()
	for n := range 10 {
		i := testIncident(t, s, now.Add(time.Duration(n)*time.Minute))
		writeArtifact(t, i, "heap.pprof", 25, 25)
	}
	entries, err := os.ReadDir(s.root.Name())
	if err != nil || len(entries) != 4 {
		t.Fatalf("want four retained profiles: %v, %v", entries, err)
	}
}

func TestStorageSafePrune(t *testing.T) {
	dir := t.TempDir()
	s := testStorage(t, dir, 2<<20)
	now := time.Now()
	i := testIncident(t, s, now)
	writeArtifact(t, i, "summary.json", 2, 2)
	target := filepath.Join(dir, i.prefix+"unknown")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, i.prefix+"cpu.pprof")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := i.open("cpu.pprof"); err == nil {
		t.Fatal("opened symlink")
	}
	recent := testIncident(t, s, now.Add(time.Minute))
	writeArtifact(t, recent, "after.json", 2, 2)
	if err := s.prune(now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.root.Stat(i.prefix + "summary.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired summary not removed: %v", err)
	}
	if _, err := s.root.Stat(recent.prefix + "after.json"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
		t.Fatalf("unknown file modified: %q, %v", data, err)
	}
	if _, err := os.Readlink(link); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := newStorage(alias, 2<<20, time.Hour); err == nil {
		t.Fatal("accepted symlink directory")
	}
}
