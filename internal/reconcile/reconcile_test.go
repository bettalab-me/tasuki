package reconcile

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/bettalab-me/tasuki/internal/vm"
)

type fakeDriver struct {
	vms     []vm.Info
	stopped []string
	deleted []string
}

func (d *fakeDriver) List(context.Context) ([]vm.Info, error) { return d.vms, nil }
func (d *fakeDriver) Stop(_ context.Context, name string, _ time.Duration) error {
	d.stopped = append(d.stopped, name)
	return nil
}
func (d *fakeDriver) Delete(_ context.Context, name string) error {
	d.deleted = append(d.deleted, name)
	return nil
}

type fakeGitHub struct {
	runners  map[string]int
	busy     map[int64]int // removals refused while > 0
	removed  []int64
	attempts int
}

func (g *fakeGitHub) GetRunnerByName(_ context.Context, name string) (*scaleset.RunnerReference, error) {
	if id, ok := g.runners[name]; ok {
		return &scaleset.RunnerReference{ID: id, Name: name}, nil
	}
	return nil, nil
}

func (g *fakeGitHub) RemoveRunner(_ context.Context, id int64) error {
	g.attempts++
	if g.busy[id] > 0 {
		g.busy[id]--
		return fmt.Errorf("bad request: %w: runner is currently running a job", scaleset.JobStillRunningError)
	}
	g.removed = append(g.removed, id)
	return nil
}

func TestCleanupOnlyTouchesRunnerVMs(t *testing.T) {
	d := &fakeDriver{vms: []vm.Info{
		{Name: "xcode-26.6", Source: "local"},
		{Name: "tasuki-macos-26-xcode-26-6-a1b2c3", Source: "local", Running: true},
		{Name: "tasuki-macos-15-xcode-16-4-00ff00", Source: "local"},
		{Name: "ghcr.io/cirruslabs/macos-tahoe-vanilla:26.6.2", Source: "OCI"},
		{Name: "tasuki-e2e-xcode-26.6-9086eb45", Source: "local"},
		{Name: "my-test-vm", Source: "local", Running: true},
	}}
	g := &fakeGitHub{runners: map[string]int{"tasuki-macos-26-xcode-26-6-a1b2c3": 13}}
	j := NewJanitor(g, slog.New(slog.DiscardHandler))
	removed, err := Cleanup(context.Background(), d, g, j, "tasuki", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(removed)
	want := []string{"tasuki-macos-15-xcode-16-4-00ff00", "tasuki-macos-26-xcode-26-6-a1b2c3"}
	if fmt.Sprint(removed) != fmt.Sprint(want) || fmt.Sprint(d.deleted) != fmt.Sprint(removed) && len(d.deleted) != 2 {
		t.Fatalf("removed %v, deleted %v", removed, d.deleted)
	}
	if len(d.stopped) != 1 || d.stopped[0] != "tasuki-macos-26-xcode-26-6-a1b2c3" {
		t.Fatalf("stopped %v", d.stopped)
	}
	if len(g.removed) != 1 || g.removed[0] != 13 {
		t.Fatalf("runner registrations removed: %v", g.removed)
	}
}

func TestJanitorRetriesWhileJobRuns(t *testing.T) {
	g := &fakeGitHub{busy: map[int64]int{13: 2}}
	j := NewJanitor(g, slog.New(slog.DiscardHandler))
	ctx := context.Background()
	j.Remove(ctx, 13, "vm")
	if j.Pending() != 1 {
		t.Fatal("refused removal should be queued")
	}
	j.retry(ctx) // still busy
	if j.Pending() != 1 {
		t.Fatal("should still be pending")
	}
	j.retry(ctx)
	if j.Pending() != 0 || len(g.removed) != 1 {
		t.Fatalf("pending %d, removed %v", j.Pending(), g.removed)
	}
}

func TestJanitorGivesUp(t *testing.T) {
	g := &fakeGitHub{busy: map[int64]int{13: 100}}
	j := NewJanitor(g, slog.New(slog.DiscardHandler))
	j.maxAge = 0
	j.Remove(context.Background(), 13, "vm")
	j.retry(context.Background())
	if j.Pending() != 0 {
		t.Fatal("should give up after maxAge")
	}
}
