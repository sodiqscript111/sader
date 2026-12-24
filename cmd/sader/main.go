package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"github.com/sodiqscript111/sader/pkg/receipt"
)

const usage = `usage: sader watch [flags]

watch   print a receipt for every sandbox or container when it dies
`

func main() {
	if len(os.Args) < 2 || os.Args[1] != "watch" {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := watch(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "sader:", err)
		os.Exit(1)
	}
}

func watch(args []string) error {
	cfg := receipt.DefaultConfig()
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "print one JSON object per line")
	match := fs.String("match", receipt.DefaultMatch, "regular expression for the cgroup names to watch")
	fs.StringVar(&cfg.CgroupRoot, "cgroup-root", cfg.CgroupRoot, "cgroup v2 mount")
	fs.DurationVar(&cfg.Interval, "interval", cfg.Interval, "time between backup readings")
	fs.BoolVar(&cfg.Hold, "hold", false, "delay each sandbox's cgroup removal until its final numbers are read")
	fs.Parse(args)

	re, err := regexp.Compile(*match)
	if err != nil {
		return err
	}
	intervalSet := false
	fs.Visit(func(f *flag.Flag) { intervalSet = intervalSet || f.Name == "interval" })
	if cfg.Hold && !intervalSet {
		cfg.Interval = receipt.HoldInterval
	}
	if cfg.Interval < time.Millisecond {
		return fmt.Errorf("interval %v is too short", cfg.Interval)
	}
	cfg.Match = re
	cfg.OnReady = func(n int) {
		fmt.Fprintf(os.Stderr, "watching %s (%d already running), Ctrl-C to stop\n", cfg.CgroupRoot, n)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	enc := json.NewEncoder(os.Stdout)
	var failed error
	err = receipt.Watch(ctx, cfg, func(r receipt.Receipt) {
		if *asJSON {
			failed = enc.Encode(r)
		} else {
			_, failed = fmt.Println(r)
		}
		if failed != nil {
			cancel()
		}
	})
	if err != nil {
		return err
	}
	return failed
}
