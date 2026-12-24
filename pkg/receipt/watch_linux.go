package receipt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

type (
	source struct {
		cgroup string
		pid    int
	}

	watcher struct {
		cfg     Config
		epoll   int
		inotify int
		tracker *tracker
		dirs    map[int32]string
		sources map[int32]source
		pids    map[string]map[int]int32
		held    map[string]bool
	}

	change struct {
		wd   int32
		mask uint32
		name string
	}
)

const (
	sysPidfdOpen  = 434
	maxFollowed   = 16
	epollET       = 1 << 31
	maxWaitMillis = 200
)

func Watch(ctx context.Context, cfg Config, emit func(Receipt)) error {
	if _, err := os.Stat(filepath.Join(cfg.CgroupRoot, "cgroup.controllers")); err != nil {
		return fmt.Errorf("receipt: %s is not a cgroup v2 mount: %w", cfg.CgroupRoot, err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if old, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0); err == nil {
		if syscall.Setpriority(syscall.PRIO_PROCESS, 0, -20) == nil {
			defer syscall.Setpriority(syscall.PRIO_PROCESS, 0, 20-old)
		}
	}
	inotify, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return fmt.Errorf("receipt: inotify: %w", err)
	}
	defer syscall.Close(inotify)
	epoll, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return fmt.Errorf("receipt: epoll: %w", err)
	}
	defer syscall.Close(epoll)
	w := &watcher{
		cfg: cfg, epoll: epoll, inotify: inotify,
		dirs: map[int32]string{}, sources: map[int32]source{}, pids: map[string]map[int]int32{},
		held: map[string]bool{},
	}
	w.tracker = newTracker(cfg.CgroupRoot, cfg.ProcRoot, emit)
	w.tracker.released = w.release
	defer w.tracker.close()
	defer w.dropHolds()
	if err := w.listen(int32(inotify), syscall.EPOLLIN); err != nil {
		return fmt.Errorf("receipt: epoll: %w", err)
	}
	if err := w.scan("/", false); err != nil {
		return err
	}
	if cfg.OnReady != nil {
		cfg.OnReady(len(w.tracker.live))
	}
	return w.loop(ctx)
}

func (w *watcher) listen(fd int32, events uint32) error {
	return syscall.EpollCtl(w.epoll, syscall.EPOLL_CTL_ADD, int(fd), &syscall.EpollEvent{Events: events, Fd: fd})
}

func (w *watcher) loop(ctx context.Context) error {
	ready := make([]syscall.EpollEvent, 128)
	buf := make([]byte, 1<<16)
	next := time.Now().Add(w.cfg.Interval)
	var pending []string
	for ctx.Err() == nil {
		wait := int64(0)
		if len(pending) == 0 {
			wait = min(max(time.Until(next).Milliseconds()+1, 0), maxWaitMillis)
		}
		n, err := syscall.EpollWait(w.epoll, ready, int(wait))
		if err != nil && !errors.Is(err, syscall.EINTR) {
			return fmt.Errorf("receipt: epoll: %w", err)
		}
		tree := false
		for _, e := range ready[:max(n, 0)] {
			if int(e.Fd) == w.inotify {
				tree = true
				continue
			}
			w.wake(e.Fd)
		}
		if tree {
			if err := w.readTree(buf); err != nil {
				return err
			}
		}
		if len(pending) > 0 {
			cgroup := pending[0]
			pending = pending[1:]
			w.tracker.step(cgroup, time.Now())
			w.syncHold(cgroup)
			w.follow(cgroup)
			continue
		}
		if now := time.Now(); !now.Before(next) {
			for cgroup := range w.tracker.live {
				pending = append(pending, cgroup)
			}
			next = now.Add(w.cfg.Interval)
		}
	}
	return nil
}

func (w *watcher) wake(fd int32) {
	src, ok := w.sources[fd]
	if !ok {
		return
	}
	if src.pid == 0 {
		w.tracker.changed(src.cgroup, time.Now())
		w.syncHold(src.cgroup)
		w.follow(src.cgroup)
		return
	}
	w.tracker.exited(src.cgroup, src.pid, time.Now())
	w.syncHold(src.cgroup)
	if _, ok := w.sources[fd]; ok {
		syscall.Close(int(fd))
		delete(w.sources, fd)
		delete(w.pids[src.cgroup], src.pid)
	}
}

func (w *watcher) holdDir(cgroup string) string {
	return filepath.Join(w.cfg.CgroupRoot, cgroup, holdName)
}

func (w *watcher) syncHold(cgroup string) {
	c, ok := w.tracker.live[cgroup]
	switch {
	case !ok || !w.cfg.Hold:
	case c.final:
		w.dropHold(cgroup)
	case c.ran && !w.held[cgroup]:
		w.held[cgroup] = syscall.Mkdir(w.holdDir(cgroup), 0o755) == nil
	}
}

func (w *watcher) dropHold(cgroup string) {
	if w.held[cgroup] {
		syscall.Rmdir(w.holdDir(cgroup))
		delete(w.held, cgroup)
	}
}

func (w *watcher) dropHolds() {
	for cgroup := range w.held {
		w.dropHold(cgroup)
	}
}

func (w *watcher) follow(cgroup string) {
	c, ok := w.tracker.live[cgroup]
	if !ok || c.empty {
		return
	}
	followed := w.pids[cgroup]
	pids := c.reader.pids()
	if c.mainPID != 0 {
		pids = append([]int{c.mainPID}, pids...)
	}
	for _, pid := range pids {
		if _, ok := followed[pid]; ok || (len(followed) >= maxFollowed && pid != c.mainPID) {
			continue
		}
		r, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
		if errno != 0 {
			continue
		}
		fd := int32(r)
		if err := w.listen(fd, syscall.EPOLLIN); err != nil {
			syscall.Close(int(fd))
			continue
		}
		followed[pid] = fd
		w.sources[fd] = source{cgroup: cgroup, pid: pid}
	}
}

func (w *watcher) release(cgroup string) {
	w.dropHold(cgroup)
	for _, fd := range w.pids[cgroup] {
		syscall.Close(int(fd))
		delete(w.sources, fd)
	}
	delete(w.pids, cgroup)
	if c, ok := w.tracker.live[cgroup]; ok {
		delete(w.sources, int32(c.reader.events.Fd()))
	}
}

func (w *watcher) readTree(buf []byte) error {
	for {
		n, err := syscall.Read(w.inotify, buf)
		if errors.Is(err, syscall.EAGAIN) || n == 0 {
			return nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("receipt: read inotify: %w", err)
		}
		if err := w.handle(parse(buf[:n])); err != nil {
			return err
		}
	}
}

func (w *watcher) handle(changes []change) error {
	for _, c := range changes {
		switch {
		case c.mask&syscall.IN_Q_OVERFLOW != 0:
			if err := w.recover(); err != nil {
				return err
			}
		case c.mask&syscall.IN_IGNORED != 0:
			delete(w.dirs, c.wd)
		case c.mask&syscall.IN_ISDIR == 0:
		case c.mask&syscall.IN_CREATE != 0:
			if parent, ok := w.dirs[c.wd]; ok {
				if err := w.scan(path.Join(parent, c.name), true); err != nil {
					return err
				}
			}
		case c.mask&syscall.IN_DELETE != 0:
			if parent, ok := w.dirs[c.wd]; ok {
				w.tracker.removed(path.Join(parent, c.name), time.Now())
			}
		}
	}
	return nil
}

func (w *watcher) recover() error {
	now := time.Now()
	for cgroup := range w.tracker.live {
		if _, err := os.Stat(filepath.Join(w.cfg.CgroupRoot, cgroup)); errors.Is(err, os.ErrNotExist) {
			w.tracker.removed(cgroup, now)
		}
	}
	return w.scan("/", false)
}

func (w *watcher) scan(cgroup string, startKnown bool) error {
	if cgroup != "/" && w.cfg.Match.MatchString(path.Base(cgroup)) {
		return w.track(cgroup, startKnown)
	}
	dir := filepath.Join(w.cfg.CgroupRoot, cgroup)
	wd, err := syscall.InotifyAddWatch(w.inotify, dir, syscall.IN_CREATE|syscall.IN_DELETE|syscall.IN_ONLYDIR)
	if err != nil {
		return watchError(err)
	}
	w.dirs[int32(wd)] = cgroup
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if e.IsDir() {
			if err := w.scan(path.Join(cgroup, e.Name()), startKnown); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *watcher) track(cgroup string, startKnown bool) error {
	if _, ok := w.tracker.live[cgroup]; ok {
		return nil
	}
	if !startKnown {
		syscall.Rmdir(w.holdDir(cgroup))
	}
	if !w.tracker.add(cgroup, time.Now(), startKnown) {
		return nil
	}
	w.syncHold(cgroup)
	w.pids[cgroup] = map[int]int32{}
	fd := int32(w.tracker.live[cgroup].reader.events.Fd())
	w.sources[fd] = source{cgroup: cgroup}
	if err := w.listen(fd, syscall.EPOLLPRI|epollET); err != nil {
		return fmt.Errorf("receipt: watch %s: %w", cgroup, err)
	}
	w.follow(cgroup)
	return nil
}

func watchError(err error) error {
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENODEV), errors.Is(err, syscall.ENOTDIR):
		return nil
	case errors.Is(err, syscall.ENOSPC):
		return errors.New("receipt: too many inotify watches; raise fs.inotify.max_user_watches")
	}
	return fmt.Errorf("receipt: inotify watch: %w", err)
}

func parse(b []byte) []change {
	var out []change
	for len(b) >= syscall.SizeofInotifyEvent {
		size := int(binary.NativeEndian.Uint32(b[12:]))
		end := syscall.SizeofInotifyEvent + size
		if end > len(b) {
			break
		}
		out = append(out, change{
			wd:   int32(binary.NativeEndian.Uint32(b)),
			mask: binary.NativeEndian.Uint32(b[4:]),
			name: strings.TrimRight(string(b[syscall.SizeofInotifyEvent:end]), "\x00"),
		})
		b = b[end:]
	}
	return out
}
