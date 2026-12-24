package receipt

import (
	"errors"
	"regexp"
	"time"
)

type (
	Config struct {
		CgroupRoot string
		ProcRoot   string
		Match      *regexp.Regexp
		Interval   time.Duration
		Hold       bool
		OnReady    func(alreadyRunning int)
	}
)

const (
	holdName     = "sader-hold"
	HoldInterval = time.Second
	DefaultMatch = `^(runsc-.+|(docker|cri-containerd|crio|libpod)-[0-9a-f]{64}\.scope|[0-9a-f]{64})$`
)

var ErrUnsupportedOS = errors.New("receipt: watching sandboxes needs Linux")

func DefaultConfig() Config {
	return Config{
		CgroupRoot: "/sys/fs/cgroup",
		ProcRoot:   "/proc",
		Match:      regexp.MustCompile(DefaultMatch),
		Interval:   100 * time.Millisecond,
	}
}
