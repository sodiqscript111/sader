package receipt

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testMiB = 1 << 20

var testStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func fakeCgroup(t *testing.T, dir string) {
	t.Helper()
	write(t, dir, map[string]string{
		"cgroup.events":   "populated 1\nfrozen 0\n",
		"cgroup.procs":    "77\n",
		"memory.peak":     "104857600\n",
		"memory.max":      "2147483648\n",
		"memory.events":   "low 0\noom 0\noom_kill 0\noom_group_kill 0\n",
		"memory.pressure": "some avg10=0.00 avg60=0.00 avg300=0.00 total=300000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=100\n",
		"cpu.pressure":    "some avg10=0.00 avg60=0.00 avg300=0.00 total=50000\n",
		"cpu.stat":        "usage_usec 1800000\nuser_usec 1\nthrottled_usec 20000\n",
		"pids.peak":       "9\n",
	})
}

func newTest(t *testing.T) (*tracker, string, *[]Receipt) {
	t.Helper()
	root := t.TempDir()
	var got []Receipt
	tr := newTracker(root, filepath.Join(root, "proc"), func(r Receipt) { got = append(got, r) })
	t.Cleanup(tr.close)
	return tr, root, &got
}

func TestReceiptAfterCleanExit(t *testing.T) {
	tr, root, got := newTest(t)
	dir := filepath.Join(root, "runsc-1")
	fakeCgroup(t, dir)
	write(t, filepath.Join(root, "proc", "77"), map[string]string{"cmdline": "runsc-sandbox\x00--root=/x"})
	if !tr.add("/runsc-1", testStart, true) {
		t.Fatal("add failed")
	}
	write(t, dir, map[string]string{"cgroup.events": "populated 0\n", "memory.peak": "325058560\n"})
	tr.changed("/runsc-1", testStart.Add(4200*time.Millisecond))
	tr.tick(testStart.Add(4300 * time.Millisecond))
	tr.removed("/runsc-1", testStart.Add(4400*time.Millisecond))

	if len(*got) != 1 {
		t.Fatalf("got %d receipts, want 1", len(*got))
	}
	r := (*got)[0]
	if !r.Final || r.SampleAge != 0 || r.Lived() != 4200*time.Millisecond || r.Kind != "gvisor" || r.ID != "1" {
		t.Errorf("receipt = %+v", r)
	}
	want := Stats{
		PeakBytes: 310 * testMiB, PeakExact: true, LimitBytes: 2048 * testMiB,
		CPU: 1800 * time.Millisecond, Throttled: 20 * time.Millisecond,
		MemStall: 300 * time.Millisecond, CPUStall: 50 * time.Millisecond, PidsPeak: 9,
	}
	if r.Stats != want {
		t.Errorf("stats = %+v, want %+v", r.Stats, want)
	}
	for _, s := range []string{"lived 4.20s", "peak 310 MB of 2048 MB given", "0.30s waiting for memory", "ended    exited"} {
		if !strings.Contains(r.String(), s) {
			t.Errorf("text is missing %q:\n%s", s, r)
		}
	}
	if strings.Contains(r.String(), "note") {
		t.Errorf("exact receipt carries a warning:\n%s", r)
	}
}

func TestReadAfterMainProcessExitIsFinal(t *testing.T) {
	tr, root, got := newTest(t)
	dir := filepath.Join(root, "runsc-6")
	fakeCgroup(t, dir)
	write(t, dir, map[string]string{"cgroup.procs": "76\n77\n"})
	write(t, filepath.Join(root, "proc", "76"), map[string]string{"cmdline": "runsc-gofer\x00"})
	write(t, filepath.Join(root, "proc", "77"), map[string]string{"cmdline": "runsc-sandbox\x00"})
	tr.add("/runsc-6", testStart, true)
	tr.exited("/runsc-6", 76, testStart.Add(time.Second))
	if tr.live["/runsc-6"].final {
		t.Fatal("a helper exit was taken for the end of the sandbox")
	}
	write(t, dir, map[string]string{"memory.peak": "209715200\n"})
	tr.exited("/runsc-6", 77, testStart.Add(2*time.Second))
	tr.removed("/runsc-6", testStart.Add(2050*time.Millisecond))
	r := (*got)[0]
	if !r.Final || r.Lived() != 2*time.Second || r.Stats.PeakBytes != 200*testMiB {
		t.Fatalf("receipt = %+v", r)
	}
}

func TestLateReceiptSaysSo(t *testing.T) {
	tr, root, got := newTest(t)
	fakeCgroup(t, filepath.Join(root, "runsc-2"))
	tr.add("/runsc-2", testStart, true)
	tr.removed("/runsc-2", testStart.Add(80*time.Millisecond))
	r := (*got)[0]
	if r.Final || r.SampleAge != 80*time.Millisecond || r.Stats.PeakBytes != 100*testMiB {
		t.Fatalf("receipt = %+v", r)
	}
	if !strings.Contains(r.String(), "80ms before the end") {
		t.Fatalf("late receipt has no warning:\n%s", r)
	}
}

func TestRestartInSameCgroupIsNotFinal(t *testing.T) {
	tr, root, got := newTest(t)
	dir := filepath.Join(root, "runsc-3")
	fakeCgroup(t, dir)
	tr.add("/runsc-3", testStart, true)
	write(t, dir, map[string]string{"cgroup.events": "populated 0\n"})
	tr.tick(testStart.Add(time.Second))
	write(t, dir, map[string]string{"cgroup.events": "populated 1\n"})
	tr.tick(testStart.Add(2 * time.Second))
	tr.tick(testStart.Add(9 * time.Second))
	if len(*got) != 0 {
		t.Fatalf("receipt for a running sandbox: %+v", *got)
	}
	write(t, dir, map[string]string{"cgroup.events": "populated 0\n"})
	tr.tick(testStart.Add(10 * time.Second))
	tr.tick(testStart.Add(13 * time.Second))
	if len(*got) != 1 || (*got)[0].Lived() != 10*time.Second {
		t.Fatalf("receipts = %+v", *got)
	}
}

func TestNeverRanGivesNoReceipt(t *testing.T) {
	tr, root, got := newTest(t)
	dir := filepath.Join(root, "runsc-4")
	fakeCgroup(t, dir)
	write(t, dir, map[string]string{"cgroup.events": "populated 0\n"})
	tr.add("/runsc-4", testStart, true)
	tr.removed("/runsc-4", testStart.Add(time.Second))
	if len(*got) != 0 {
		t.Fatalf("receipts = %+v", *got)
	}
}

func TestWithoutPeakFileUsesHighestSample(t *testing.T) {
	tr, root, got := newTest(t)
	dir := filepath.Join(root, "runsc-5")
	fakeCgroup(t, dir)
	os.Remove(filepath.Join(dir, "memory.peak"))
	write(t, dir, map[string]string{"memory.current": "209715200\n"})
	tr.add("/runsc-5", testStart, false)
	write(t, dir, map[string]string{"memory.current": "1048576\n", "cgroup.events": "populated 0\n", "memory.events": "oom_kill 1\n"})
	tr.changed("/runsc-5", testStart.Add(time.Second))
	tr.removed("/runsc-5", testStart.Add(time.Second))
	r := (*got)[0]
	if r.Stats.PeakExact || r.Stats.PeakBytes != 200*testMiB {
		t.Fatalf("stats = %+v", r.Stats)
	}
	for _, s := range []string{"at least 200 MB", "lived at least 1.00s", "ran out of memory"} {
		if !strings.Contains(r.String(), s) {
			t.Errorf("text is missing %q:\n%s", s, r)
		}
	}
}

func TestDefaultMatchAndIDs(t *testing.T) {
	hash := strings.Repeat("ab12", 16)
	re := regexp.MustCompile(DefaultMatch)
	for name, id := range map[string]string{
		"runsc-731894":                      "731894",
		"docker-" + hash + ".scope":         hash,
		"cri-containerd-" + hash + ".scope": hash,
		hash:                                hash,
	} {
		if !re.MatchString(name) {
			t.Errorf("%s is not watched", name)
		}
		if got := cgroupID("/x/" + name); got != id {
			t.Errorf("id of %s = %s", name, got)
		}
	}
	for _, name := range []string{"init.scope", "system.slice", "user-0.slice", "docker.service"} {
		if re.MatchString(name) {
			t.Errorf("%s should not be watched", name)
		}
	}
}

func TestReceiptJSON(t *testing.T) {
	b, err := json.Marshal(Receipt{ID: "x", Started: testStart, Ended: testStart.Add(1500 * time.Millisecond), Final: true, Stats: Stats{PeakBytes: 5}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["lived_ms"] != 1500.0 || m["peak_bytes"] != 5.0 || m["final"] != true {
		t.Fatalf("json = %s", b)
	}
}
