package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/actions/scaleset"
)

// Remover removes runner registrations.
type Remover interface {
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// Janitor removes runner registrations and retries the ones that fail:
// usually because GitHub still counts a job as running on them (a VM that
// was lost mid-job; GitHub fails such a job after a while), sometimes
// because of a network error.
type Janitor struct {
	api     Remover
	log     *slog.Logger
	maxAge  time.Duration
	mu      sync.Mutex
	pending map[int64]pending
}

type pending struct {
	name  string
	since time.Time
}

// NewJanitor returns a janitor. Call Run to retry in the background.
func NewJanitor(api Remover, log *slog.Logger) *Janitor {
	return &Janitor{api: api, log: log, maxAge: 3 * time.Hour, pending: map[int64]pending{}}
}

// Remove removes the runner now, or queues it for retries if that fails.
// Already removed runners are fine.
func (j *Janitor) Remove(ctx context.Context, runnerID int64, name string) {
	err := j.api.RemoveRunner(ctx, runnerID)
	if err == nil || isGone(err) {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.pending[runnerID]; ok {
		return
	}
	j.pending[runnerID] = pending{name: name, since: time.Now()}
	if errors.Is(err, scaleset.JobStillRunningError) {
		j.log.Info("runner registration still has a running job; will retry removing it",
			"runner", name, "runner_id", runnerID)
	} else {
		j.log.Warn("could not remove runner registration; will retry", "runner", name,
			"runner_id", runnerID, "error", err)
	}
}

// Run retries pending removals every interval until ctx ends.
func (j *Janitor) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		j.retry(ctx)
	}
}

func (j *Janitor) retry(ctx context.Context) {
	j.mu.Lock()
	todo := make(map[int64]pending, len(j.pending))
	for id, p := range j.pending {
		todo[id] = p
	}
	j.mu.Unlock()
	for id, p := range todo {
		err := j.api.RemoveRunner(ctx, id)
		done := err == nil || isGone(err)
		if !done && time.Since(p.since) > j.maxAge {
			j.log.Warn("giving up removing runner registration (GitHub drops offline ephemeral runners after a day)",
				"runner", p.name, "runner_id", id, "error", err)
			done = true
		}
		if done {
			if err == nil {
				j.log.Info("removed runner registration", "runner", p.name, "runner_id", id)
			}
			j.mu.Lock()
			delete(j.pending, id)
			j.mu.Unlock()
		}
	}
}

// Pending returns how many removals are waiting for a retry.
func (j *Janitor) Pending() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.pending)
}

func isGone(err error) bool {
	return errors.Is(err, scaleset.NotFoundError) || errors.Is(err, scaleset.RunnerNotFoundError)
}
