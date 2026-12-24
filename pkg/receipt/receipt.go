package receipt

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"
)

type (
	Receipt struct {
		ID         string
		Cgroup     string
		Kind       string
		Started    time.Time
		StartKnown bool
		Ended      time.Time
		Final      bool
		SampleAge  time.Duration
		Stats      Stats
	}

	receiptJSON struct {
		ID            string    `json:"id"`
		Cgroup        string    `json:"cgroup"`
		Kind          string    `json:"kind"`
		Started       time.Time `json:"started"`
		StartKnown    bool      `json:"start_known"`
		Ended         time.Time `json:"ended"`
		LivedMS       int64     `json:"lived_ms"`
		Final         bool      `json:"final"`
		SampleAgeMS   int64     `json:"sample_age_ms"`
		PeakBytes     uint64    `json:"peak_bytes"`
		PeakExact     bool      `json:"peak_exact"`
		LimitBytes    uint64    `json:"limit_bytes"`
		CPUMS         int64     `json:"cpu_ms"`
		ThrottledMS   int64     `json:"throttled_ms"`
		MemoryStallMS int64     `json:"memory_stall_ms"`
		CPUStallMS    int64     `json:"cpu_stall_ms"`
		PidsPeak      uint64    `json:"pids_peak"`
		OOMKills      uint64    `json:"oom_kills"`
	}
)

func (r Receipt) Lived() time.Duration { return r.Ended.Sub(r.Started) }

func (r Receipt) MarshalJSON() ([]byte, error) {
	return json.Marshal(receiptJSON{
		ID: r.ID, Cgroup: r.Cgroup, Kind: r.Kind,
		Started: r.Started, StartKnown: r.StartKnown, Ended: r.Ended,
		LivedMS: r.Lived().Milliseconds(), Final: r.Final, SampleAgeMS: r.SampleAge.Milliseconds(),
		PeakBytes: r.Stats.PeakBytes, PeakExact: r.Stats.PeakExact, LimitBytes: r.Stats.LimitBytes,
		CPUMS: r.Stats.CPU.Milliseconds(), ThrottledMS: r.Stats.Throttled.Milliseconds(),
		MemoryStallMS: r.Stats.MemStall.Milliseconds(), CPUStallMS: r.Stats.CPUStall.Milliseconds(),
		PidsPeak: r.Stats.PidsPeak, OOMKills: r.Stats.OOMKills,
	})
}

func (r Receipt) String() string {
	var b strings.Builder
	lived := seconds(r.Lived())
	if !r.StartKnown {
		lived = "at least " + lived
	}
	fmt.Fprintf(&b, "sandbox %s   %s   lived %s\n", shortID(r.ID), r.Kind, lived)

	peak := "peak " + mib(r.Stats.PeakBytes)
	if !r.Stats.PeakExact {
		peak = "at least " + mib(r.Stats.PeakBytes)
	}
	if r.Stats.LimitBytes > 0 {
		peak += " of " + mib(r.Stats.LimitBytes) + " given"
	}
	fmt.Fprintf(&b, "  memory   %s\n", peak)
	fmt.Fprintf(&b, "  cpu      %s\n", seconds(r.Stats.CPU))
	fmt.Fprintf(&b, "  slowed   %s waiting for memory, %s waiting for cpu\n", seconds(r.Stats.MemStall), seconds(r.Stats.CPUStall))
	ended := "exited"
	if r.Stats.OOMKills > 0 {
		ended = "ran out of memory (killed)"
	}
	fmt.Fprintf(&b, "  ended    %s\n", ended)
	if !r.Final {
		fmt.Fprintf(&b, "  note     last reading was %dms before the end, real numbers may be higher\n", r.SampleAge.Milliseconds())
	}
	return b.String()
}

func cgroupID(cgroup string) string {
	id := strings.TrimSuffix(path.Base(cgroup), ".scope")
	for _, prefix := range []string{"cri-containerd-", "docker-", "crio-", "libpod-", "runsc-"} {
		if rest, ok := strings.CutPrefix(id, prefix); ok {
			return rest
		}
	}
	return id
}

func shortID(id string) string {
	if len(id) == 64 {
		return id[:12]
	}
	return id
}

func seconds(d time.Duration) string { return fmt.Sprintf("%.2fs", d.Seconds()) }

func mib(b uint64) string { return fmt.Sprintf("%.0f MB", float64(b)/(1<<20)) }
