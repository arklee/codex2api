package diagnostics

import (
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	jsonReserve = 512 << 10
	stampLayout = "20060102T150405.000000000Z"
)

// 平铺文件，按 UTC 时间排序，同一次事件共用随机前缀。只认完整匹配的文件。
var storedName = regexp.MustCompile(`^(codex2api-diag-([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)-[A-Z2-7]{26,}-)(.+)$`)

func validArtifact(name string) bool {
	switch name {
	case "summary.json", "after.json", "cpu.pprof", "heap.pprof", "goroutine.pprof":
		return true
	}
	return false
}

type storage struct {
	root  *os.Root
	limit int64
	age   time.Duration
}

func newStorage(dir string, limit int64, age time.Duration) (*storage, error) {
	if strings.TrimSpace(dir) == "" || limit < 2*jsonReserve || age < 0 {
		return nil, errors.New("diagnostics: invalid directory, size limit or retention")
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("diagnostics: expected a non-symlink directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, errors.New("diagnostics: directory changed while opening")
	}
	return &storage{root: root, limit: limit, age: age}, nil
}

func (s *storage) prune(now time.Time) error {
	_, err := s.clean(now, 0)
	return err
}

// 从最新事件开始保留，避免只清掉同一事件的部分文件。
func (s *storage) clean(now time.Time, reserve int64) (int64, error) {
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return 0, err
	}
	free := s.limit
	for pos := len(entries); pos > 0; {
		end := pos
		pos--
		m := storedName.FindStringSubmatch(entries[pos].Name())
		if m == nil {
			continue
		}
		when, err := time.Parse(stampLayout, m[2])
		if err != nil {
			continue
		}
		for pos > 0 && strings.HasPrefix(entries[pos-1].Name(), m[1]) {
			pos--
		}
		var files []string
		var size int64
		for _, entry := range entries[pos:end] {
			if !validArtifact(strings.TrimPrefix(entry.Name(), m[1])) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return 0, err
			}
			if info.Mode().IsRegular() {
				files = append(files, entry.Name())
				size += info.Size()
			}
		}
		if (s.age == 0 || now.Sub(when) < s.age) && size <= free-reserve {
			free -= size
			continue
		}
		for _, name := range files {
			if err := s.root.Remove(name); err != nil {
				return 0, err
			}
		}
	}
	return free, nil
}

type incident struct {
	root   *os.Root
	prefix string

	mu       sync.Mutex
	free     int64
	reserved int64
}

func (s *storage) create(now time.Time) (*incident, error) {
	// 即使历史记录接近限额，也为本次 profile 留出可用预算的至少四分之一。
	const metadata = 2 * jsonReserve
	free, err := s.clean(now, metadata+(s.limit-metadata+3)/4)
	if err != nil {
		return nil, err
	}
	prefix := "codex2api-diag-" + now.UTC().Format(stampLayout) + "-" + rand.Text() + "-"
	return &incident{root: s.root, prefix: prefix, free: free, reserved: metadata}, nil
}

func (i *incident) open(name string) (io.WriteCloser, error) {
	if !validArtifact(name) {
		return nil, fs.ErrInvalid
	}
	f, err := i.root.OpenFile(i.prefix+name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	w := &artifactWriter{file: f, incident: i}
	if strings.HasSuffix(name, ".json") {
		w.reserved = jsonReserve
	}
	return w, nil
}

type artifactWriter struct {
	file     *os.File
	incident *incident
	reserved int64
}

func (w *artifactWriter) Close() error { return w.file.Close() }

func (w *artifactWriter) Write(p []byte) (int, error) {
	i := w.incident
	i.mu.Lock()
	defer i.mu.Unlock()
	available := i.free - i.reserved + w.reserved
	n, err := w.file.Write(p[:min(int64(len(p)), available)])
	i.free -= int64(n)
	used := min(w.reserved, int64(n))
	w.reserved -= used
	i.reserved -= used
	if err == nil && n < len(p) {
		err = errors.New("diagnostics: storage limit exceeded")
	}
	return n, err
}
