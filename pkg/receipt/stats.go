package receipt

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type (
	Stats struct {
		PeakBytes  uint64
		PeakExact  bool
		LimitBytes uint64
		CPU        time.Duration
		Throttled  time.Duration
		MemStall   time.Duration
		CPUStall   time.Duration
		PidsPeak   uint64
		OOMKills   uint64
	}

	reader struct {
		events *os.File
		procs  *os.File
		files  map[string]*os.File
		buf    []byte
	}
)

var (
	coreFiles  = []string{"memory.peak", "memory.events", "cpu.stat"}
	extraFiles = []string{"memory.pressure", "cpu.pressure", "pids.peak", "memory.max"}
)

func openReader(dir string) (*reader, error) {
	events, err := os.Open(filepath.Join(dir, "cgroup.events"))
	if err != nil {
		return nil, err
	}
	r := &reader{events: events, files: map[string]*os.File{}, buf: make([]byte, 4096)}
	r.procs, _ = os.Open(filepath.Join(dir, "cgroup.procs"))
	for _, name := range append(append([]string{"memory.current"}, coreFiles...), extraFiles...) {
		if f, err := os.Open(filepath.Join(dir, name)); err == nil {
			r.files[name] = f
		}
	}
	return r, nil
}

func (r *reader) close() {
	r.events.Close()
	r.procs.Close()
	for _, f := range r.files {
		f.Close()
	}
}

func (r *reader) read(f *os.File) (string, error) {
	n, err := f.ReadAt(r.buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return string(r.buf[:n]), nil
}

func (r *reader) populated() (bool, error) {
	s, err := r.read(r.events)
	if err != nil {
		return false, err
	}
	return field(s, "populated") == 1, nil
}

func (r *reader) pids() []int {
	s, err := r.read(r.procs)
	if err != nil {
		return nil
	}
	var out []int
	for _, f := range strings.Fields(s) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 0 {
			out = append(out, pid)
		}
	}
	return out
}

func (r *reader) stats(prev Stats) (Stats, bool) {
	st := prev
	core := coreFiles
	if r.files["memory.peak"] == nil {
		core = append([]string{"memory.current"}, coreFiles[1:]...)
	}
	for _, name := range core {
		if !r.load(name, &st) {
			return prev, false
		}
	}
	for _, name := range extraFiles {
		if !r.load(name, &st) {
			break
		}
	}
	return st, true
}

func (r *reader) load(name string, st *Stats) bool {
	f, ok := r.files[name]
	if !ok {
		return true
	}
	s, err := r.read(f)
	if err != nil {
		return false
	}
	switch name {
	case "memory.peak":
		st.PeakBytes, st.PeakExact = number(s), true
	case "memory.current":
		st.PeakBytes = max(st.PeakBytes, number(s))
	case "memory.events":
		st.OOMKills = field(s, "oom_kill")
	case "cpu.stat":
		st.CPU = micros(field(s, "usage_usec"))
		st.Throttled = micros(field(s, "throttled_usec"))
	case "memory.pressure":
		st.MemStall = stall(s)
	case "cpu.pressure":
		st.CPUStall = stall(s)
	case "pids.peak":
		st.PidsPeak = number(s)
	case "memory.max":
		st.LimitBytes = number(s)
	}
	return true
}

func number(s string) uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return v
}

func field(s, key string) uint64 {
	for line := range strings.Lines(s) {
		if k, v, ok := strings.Cut(line, " "); ok && k == key {
			return number(v)
		}
	}
	return 0
}

func stall(s string) time.Duration {
	for line := range strings.Lines(s) {
		if !strings.HasPrefix(line, "some ") {
			continue
		}
		if _, v, ok := strings.Cut(line, "total="); ok {
			return micros(number(v))
		}
	}
	return 0
}

func micros(v uint64) time.Duration { return time.Duration(v) * time.Microsecond }
