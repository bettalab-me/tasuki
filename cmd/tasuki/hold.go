package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bettalab-me/tasuki/internal/control"
)

// holdRetryDelay is how often `tasuki hold -retry` tries again.
const holdRetryDelay = 2 * time.Second

// cmdHold keeps a slot for a VM that tasuki does not run, such as an
// interactive VM, so tasuki starts no more VMs than the host allows.
//
// Lines on stdout, for scripts:
//
//	held slot N   the slot is held
//	not running   tasuki does not answer (with -retry: trying again)
//	lost          tasuki ended the hold (with -retry: asking again)
//
// It holds until stdin reaches end of file or it gets SIGINT, SIGTERM or
// SIGHUP, then exits 0.
func cmdHold(args []string) error {
	fs, path := newFlags("hold")
	name := fs.String("name", "hold", "name shown in `tasuki status` and the log")
	retry := fs.Bool("retry", false, "keep trying while tasuki is not running, and ask again if the hold is lost")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("hold: unexpected arguments %q", fs.Args())
	}
	if !control.ValidHoldName(*name) {
		return fmt.Errorf("hold: -name %q: use 1 to 64 letters, digits or ._:-, starting with a letter or digit", *name)
	}
	c, err := controlClient(*path)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() { <-sigs; cancel() }()
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()

	last := ""
	say := func(line string) {
		if line != last {
			fmt.Println(line)
			last = line
		}
	}
	for {
		if last != "not running" {
			fmt.Fprintf(os.Stderr, "waiting for a slot as %q (ahead of jobs)...\n", *name)
		}
		err := c.Hold(ctx, *name, func(slot int) {
			say(fmt.Sprintf("held slot %d", slot))
			fmt.Fprintln(os.Stderr, "holding; close stdin or press Ctrl-C to release")
		})
		switch {
		case err == nil:
			return nil // ctx ended: released
		case errors.Is(err, control.ErrNotRunning):
			if last != "not running" {
				fmt.Fprintln(os.Stderr, "tasuki:", err)
			}
			say("not running")
		case errors.Is(err, control.ErrHoldLost):
			fmt.Fprintln(os.Stderr, "tasuki:", err)
			say("lost")
		default:
			return err
		}
		if !*retry {
			return exitCode(1)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(holdRetryDelay):
		}
	}
}
