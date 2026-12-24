package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type (
	job struct {
		id     string
		fill   int
		life   time.Duration
		wall   time.Duration
		peak   uint64
		cpu    int64
		runErr error
	}

	receipt struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		LivedMS  int64  `json:"lived_ms"`
		Final    bool   `json:"final"`
		AgeMS    int64  `json:"sample_age_ms"`
		Peak     uint64 `json:"peak_bytes"`
		CPUMS    int64  `json:"cpu_ms"`
		OOMKills uint64 `json:"oom_kills"`
	}
)

const (
	root = "/sys/fs/cgroup"
	mib  = 1 << 20
)

func main() {
	n := flag.Int("n", 100, "number of sandboxes")
	parallel := flag.Int("parallel", 10, "how many run at once")
	runtime := flag.String("runtime", "runsc", "runsc (gVisor) or plain (ordinary cgroup)")
	minLife := flag.Duration("min", time.Second, "shortest lifetime")
	maxLife := flag.Duration("max", 5*time.Second, "longest lifetime")
	sader := flag.String("sader", "sader", "sader binary")
	hold := flag.Bool("hold", false, "run sader with -hold")
	memhog := flag.String("memhog", "/usr/local/bin/memhog", "memhog binary")
	flag.Parse()
	log.SetFlags(0)

	watch := exec.Command(*sader, "watch", "-json", "-match", `^sbtest-\d+$`, "-hold="+strconv.FormatBool(*hold))
	out, err := watch.StdoutPipe()
	check(err)
	ready, err := watch.StderrPipe()
	check(err)
	check(watch.Start())
	if _, err := bufio.NewReader(ready).ReadString('\n'); err != nil {
		log.Fatal("sader did not start: ", err)
	}
	var receipts []receipt
	read := make(chan struct{})
	go func() {
		defer close(read)
		for sc := bufio.NewScanner(out); sc.Scan(); {
			var r receipt
			check(json.Unmarshal(sc.Bytes(), &r))
			receipts = append(receipts, r)
		}
	}()

	rng := rand.New(rand.NewPCG(1, 2))
	jobs := make([]*job, *n)
	for i := range jobs {
		jobs[i] = &job{
			id:   fmt.Sprintf("sbtest-%03d", i),
			fill: 20 + rng.IntN(181),
			life: *minLife + time.Duration(rng.Int64N(int64(*maxLife-*minLife)+1)),
		}
	}
	start := time.Now()
	var wg sync.WaitGroup
	slots := make(chan struct{}, *parallel)
	for _, j := range jobs {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			began := time.Now()
			if *runtime == "plain" {
				j.runErr = plain(j, *memhog)
			} else {
				j.runErr = gvisor(j, *memhog)
			}
			j.wall = time.Since(began)
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	time.Sleep(3 * time.Second)
	check(watch.Process.Signal(syscall.SIGTERM))
	<-read
	check(watch.Wait())
	cpu := watch.ProcessState.UserTime() + watch.ProcessState.SystemTime()
	report(jobs, receipts, *runtime == "plain")
	if left, _ := filepath.Glob(root + "/sbtest-*"); len(left) > 0 {
		fmt.Printf("LEFT BEHIND: %d cgroups, e.g. %s\n", len(left), left[0])
	}
	fmt.Printf("sader itself used %v of cpu over %v (%.1f%% of one core)\n",
		cpu.Round(time.Millisecond), elapsed.Round(time.Second), 100*cpu.Seconds()/elapsed.Seconds())
}

func report(jobs []*job, receipts []receipt, exact bool) {
	byID := map[string][]receipt{}
	for _, r := range receipts {
		byID[r.ID] = append(byID[r.ID], r)
	}
	var good, final, missing, duplicate, failed int
	var extra, late []int64
	var worstCPU int64
	var problems []string
	for _, j := range jobs {
		if j.runErr != nil {
			failed++
			problems = append(problems, fmt.Sprintf("%s did not run: %v", j.id, j.runErr))
			continue
		}
		rs := byID[j.id]
		if len(rs) == 0 {
			missing++
			problems = append(problems, j.id+" has no receipt")
			continue
		}
		if len(rs) > 1 {
			duplicate++
		}
		r := rs[0]
		if r.Final {
			final++
		} else {
			late = append(late, r.AgeMS)
		}
		over := int64(r.Peak)/mib - int64(j.fill)
		extra = append(extra, over)
		ok := r.Final && over >= 0 && over <= 64 && r.LivedMS >= j.life.Milliseconds() && r.LivedMS <= j.wall.Milliseconds()
		if exact {
			cpuOff := max(r.CPUMS-j.cpu, j.cpu-r.CPUMS)
			worstCPU = max(worstCPU, cpuOff)
			ok = r.Final && r.Peak == j.peak && cpuOff <= 20
		}
		if ok {
			good++
		} else {
			problems = append(problems, fmt.Sprintf("%s fill=%dMB life=%v wall=%v true_peak=%d true_cpu=%dms -> %+v", j.id, j.fill, j.life.Round(time.Millisecond), j.wall.Round(time.Millisecond), j.peak, j.cpu, r))
		}
	}
	fmt.Printf("sandboxes %d, failed to run %d, receipts %d, missing %d, duplicate %d\n", len(jobs), failed, len(receipts), missing, duplicate)
	fmt.Printf("read after the last process exited: %d, correct: %d\n", final, good)
	if exact {
		fmt.Printf("correct means peak memory equal to the byte; largest cpu time difference %dms\n", worstCPU)
	}
	if len(extra) > 0 {
		slices.Sort(extra)
		fmt.Printf("peak minus filled memory, MB: min %d median %d max %d\n", extra[0], extra[len(extra)/2], extra[len(extra)-1])
	}
	if len(late) > 0 {
		slices.Sort(late)
		fmt.Printf("late receipts, ms before the end: min %d median %d max %d\n", late[0], late[len(late)/2], late[len(late)-1])
	}
	for _, p := range problems[:min(len(problems), 8)] {
		fmt.Println("  ", p)
	}
}

func args(j *job, memhog string) []string {
	return []string{memhog, "-total", strconv.Itoa(j.fill), "-hot", "5", "-addr", "", "-for", j.life.String()}
}

func plain(j *job, memhog string) error {
	dir := filepath.Join(root, j.id)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	defer remove(dir)
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	a := args(j, memhog)
	cmd := exec.Command(a[0], a[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(f.Fd())}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	peak, err := os.ReadFile(filepath.Join(dir, "memory.peak"))
	if err != nil {
		return err
	}
	stat, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return err
	}
	j.peak, _ = strconv.ParseUint(strings.TrimSpace(string(peak)), 10, 64)
	usec, _ := strconv.ParseInt(strings.Fields(string(stat))[1], 10, 64)
	j.cpu = usec / 1000
	return nil
}

func remove(dir string) {
	for range 1000 {
		if err := os.Remove(dir); err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	log.Printf("could not remove %s", dir)
}

func gvisor(j *job, memhog string) error {
	bundle, err := os.MkdirTemp("", j.id)
	if err != nil {
		return err
	}
	defer os.RemoveAll(bundle)
	spec := map[string]any{
		"ociVersion": "1.0.0",
		"process":    map[string]any{"args": args(j, memhog), "cwd": "/", "user": map[string]any{"uid": 0, "gid": 0}},
		"root":       map[string]any{"path": "/", "readonly": true},
		"mounts":     []map[string]any{{"destination": "/proc", "type": "proc", "source": "proc"}},
		"linux": map[string]any{
			"cgroupsPath": "/" + j.id,
			"namespaces":  []map[string]any{{"type": "pid"}, {"type": "mount"}, {"type": "network"}},
			"resources":   map[string]any{"memory": map[string]any{"limit": 512 * mib}},
		},
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), b, 0o644); err != nil {
		return err
	}
	cmd := exec.Command("runsc", "--network=none", "--platform=systrap", "run", "-bundle", bundle, j.id)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %.300s", err, out)
	}
	return nil
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
