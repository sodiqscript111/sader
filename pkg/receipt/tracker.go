package receipt

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type (
	tracked struct {
		cgroup     string
		reader     *reader
		started    time.Time
		startKnown bool
		kind       string
		ran        bool
		sampledAt  time.Time
		stats      Stats
		mainPID    int
		mainExited bool
		empty      bool
		final      bool
		endedAt    time.Time
	}

	tracker struct {
		root string
		proc string
		live map[string]*tracked
		emit func(Receipt)

		released func(cgroup string)
	}
)

const emptyGrace = 2 * time.Second

func newTracker(root, proc string, emit func(Receipt)) *tracker {
	return &tracker{root: root, proc: proc, live: map[string]*tracked{}, emit: emit, released: func(string) {}}
}

func (t *tracker) add(cgroup string, now time.Time, startKnown bool) bool {
	if _, ok := t.live[cgroup]; ok {
		return true
	}
	r, err := openReader(filepath.Join(t.root, filepath.FromSlash(cgroup)))
	if err != nil {
		return false
	}
	c := &tracked{cgroup: cgroup, reader: r, started: now, startKnown: startKnown, kind: "container"}
	t.live[cgroup] = c
	t.sample(c, now)
	return true
}

func (t *tracker) sample(c *tracked, now time.Time) {
	populated, err := c.reader.populated()
	if err != nil || (c.empty && !populated) {
		return
	}
	stats, ok := c.reader.stats(c.stats)
	if !ok {
		return
	}
	c.stats, c.sampledAt = stats, now
	if populated {
		c.ran, c.empty = true, false
		if c.mainPID == 0 {
			t.identify(c)
		}
	} else {
		c.empty = c.ran
	}
	done := c.empty || c.mainExited
	if done && !c.final {
		c.endedAt = now
	}
	c.final = done
}

func (t *tracker) tick(now time.Time) {
	for cgroup := range t.live {
		t.step(cgroup, now)
	}
}

func (t *tracker) step(cgroup string, now time.Time) {
	c, ok := t.live[cgroup]
	if !ok {
		return
	}
	t.sample(c, now)
	if c.empty && now.Sub(c.endedAt) >= emptyGrace {
		t.finish(c, now)
	}
}

func (t *tracker) changed(cgroup string, now time.Time) {
	if c, ok := t.live[cgroup]; ok {
		t.sample(c, now)
	}
}

func (t *tracker) exited(cgroup string, pid int, now time.Time) {
	c, ok := t.live[cgroup]
	if !ok {
		return
	}
	if pid == c.mainPID {
		c.mainExited = true
	}
	t.sample(c, now)
}

func (t *tracker) removed(cgroup string, now time.Time) {
	if c, ok := t.live[cgroup]; ok {
		t.finish(c, now)
	}
}

func (t *tracker) finish(c *tracked, now time.Time) {
	t.released(c.cgroup)
	c.reader.close()
	delete(t.live, c.cgroup)
	if !c.ran {
		return
	}
	ended := now
	if c.final {
		ended = c.endedAt
	}
	t.emit(Receipt{
		ID: cgroupID(c.cgroup), Cgroup: c.cgroup, Kind: c.kind,
		Started: c.started, StartKnown: c.startKnown, Ended: ended,
		Final: c.final, SampleAge: max(0, ended.Sub(c.sampledAt)), Stats: c.stats,
	})
}

func (t *tracker) close() {
	for _, c := range t.live {
		c.reader.close()
	}
}

func (t *tracker) identify(c *tracked) {
	for _, pid := range c.reader.pids() {
		cmd, err := os.ReadFile(filepath.Join(t.proc, strconv.Itoa(pid), "cmdline"))
		if err != nil {
			continue
		}
		if strings.HasPrefix(string(cmd), "runsc-") {
			c.kind = "gvisor"
		}
		if strings.HasPrefix(string(cmd), "runsc-sandbox") {
			c.mainPID = pid
			return
		}
	}
}
