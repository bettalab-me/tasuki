package control

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bettalab-me/tasuki/internal/scheduler"
)

type fakeDaemon struct{ sched *scheduler.Scheduler }

func (f *fakeDaemon) Status() Status   { return Status{Scheduler: f.sched.Snapshot()} }
func (f *fakeDaemon) SetDraining(bool) {}
func (f *fakeDaemon) Hold(ctx context.Context, name string) (int, func(), error) {
	sl, err := f.sched.AcquireFirst(ctx, "hold:"+name)
	if err != nil {
		return 0, nil, err
	}
	return sl.ID, sl.Release, nil
}

// serve starts the control server on a short socket path (macOS limits
// socket paths to 104 bytes, which t.TempDir() can exceed).
func serve(t *testing.T, d Daemon) (*Client, context.CancelFunc, <-chan error) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "tasuki-ctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, dir, d) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, SocketName)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Cleanup(cancel)
	return NewClient(dir), cancel, done
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHoldWaitsHoldsAndReleases(t *testing.T) {
	sched := scheduler.New(1, nil, nil)
	c, _, _ := serve(t, &fakeDaemon{sched: sched})

	job, _ := sched.Acquire(context.Background(), "job")
	ctx, cancel := context.WithCancel(context.Background())
	granted := make(chan int, 1)
	done := make(chan error, 1)
	go func() { done <- c.Hold(ctx, "lab", func(slot int) { granted <- slot }) }()

	waitFor(t, "the hold to queue", func() bool { return len(sched.Snapshot().Waiting) == 1 })
	select {
	case <-granted:
		t.Fatal("granted while the only slot is busy")
	case <-time.After(20 * time.Millisecond):
	}
	job.Release()
	if slot := <-granted; slot != 0 {
		t.Fatalf("slot = %d", slot)
	}
	if n := len(sched.Snapshot().Held); n != 1 {
		t.Fatalf("held = %d, want 1", n)
	}

	cancel() // the client hangs up
	if err := <-done; err != nil {
		t.Fatalf("Hold after cancel = %v, want nil", err)
	}
	waitFor(t, "the slot to be released", func() bool { return len(sched.Snapshot().Held) == 0 })
}

func TestHoldCancelledWhileWaiting(t *testing.T) {
	sched := scheduler.New(1, nil, nil)
	c, _, _ := serve(t, &fakeDaemon{sched: sched})
	job, _ := sched.Acquire(context.Background(), "job")
	defer job.Release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Hold(ctx, "lab", func(int) { t.Error("granted") }) }()
	waitFor(t, "the hold to queue", func() bool { return len(sched.Snapshot().Waiting) == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Hold = %v, want nil", err)
	}
	waitFor(t, "the queue to empty", func() bool { return len(sched.Snapshot().Waiting) == 0 })
}

func TestHoldLostWhenServerStops(t *testing.T) {
	sched := scheduler.New(1, nil, nil)
	c, stop, served := serve(t, &fakeDaemon{sched: sched})
	granted := make(chan int, 1)
	done := make(chan error, 1)
	go func() {
		done <- c.Hold(context.Background(), "lab", func(slot int) { granted <- slot })
	}()
	<-granted
	stop()
	if err := <-done; !errors.Is(err, ErrHoldLost) {
		t.Fatalf("Hold = %v, want ErrHoldLost", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve = %v", err)
	}
	if n := len(sched.Snapshot().Held); n != 0 {
		t.Fatalf("held = %d after the server stopped", n)
	}
}

func TestHoldNotRunning(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "tasuki-ctl-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	err = NewClient(dir).Hold(context.Background(), "lab", func(int) {})
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Hold = %v, want ErrNotRunning", err)
	}
}

func TestHoldRejectsBadName(t *testing.T) {
	c, _, _ := serve(t, &fakeDaemon{sched: scheduler.New(1, nil, nil)})
	err := c.Hold(context.Background(), "../x", func(int) {})
	if err == nil || errors.Is(err, ErrHoldLost) {
		t.Fatalf("Hold = %v, want a 400 error", err)
	}
}
