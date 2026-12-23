// Package scheduler hands out the host's VM slots to pools in arrival order.
//
// The host can run only a few macOS VMs at once. Every pool asks the
// scheduler for a slot before it boots a VM and gives the slot back after the
// VM is deleted. Requests are served first come, first served, so a busy pool
// cannot starve another one. A pool may have a head start: its requests are
// queued as if they had arrived that much earlier. A request is passed only
// by those that arrive within the head start after it, so this starves
// nobody either.
//
// A request made with AcquireFirst (a slot held for someone else's VM, see
// `tasuki hold`) goes ahead of all the others, whatever their head start.
package scheduler

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// ForeignCounter reports how many VMs not managed by tasuki are running and
// therefore take capacity away from the slots.
type ForeignCounter func(ctx context.Context) (int, error)

// Scheduler is safe for concurrent use.
type Scheduler struct {
	max     int
	foreign ForeignCounter
	log     *slog.Logger

	mu           sync.Mutex
	held         []bool // index = slot ID
	queue        []*waiter
	foreignCount int
}

type waiter struct {
	owner string
	since time.Time
	first bool      // queued with AcquireFirst: ahead of all that are not
	rank  time.Time // since minus the head start: the order among the others
	ch    chan int  // receives the granted slot ID
}

// Slot is a granted VM slot. Release it exactly once (extra calls are no-ops).
type Slot struct {
	ID   int
	s    *Scheduler
	once sync.Once
}

// New returns a scheduler with max slots. foreign may be nil.
func New(max int, foreign ForeignCounter, log *slog.Logger) *Scheduler {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Scheduler{max: max, foreign: foreign, log: log, held: make([]bool, max)}
}

// Acquire waits for a free slot, in arrival order. It returns ctx.Err() if
// ctx ends first.
func (s *Scheduler) Acquire(ctx context.Context, owner string) (*Slot, error) {
	return s.acquire(ctx, owner, false, 0)
}

// AcquireAhead is Acquire with a head start: the request is queued as if it
// had arrived headStart earlier. It passes the requests that arrived less
// than headStart before it, and none that has waited longer. It never takes a
// slot that is in use.
func (s *Scheduler) AcquireAhead(ctx context.Context, owner string, headStart time.Duration) (*Slot, error) {
	return s.acquire(ctx, owner, false, headStart)
}

// AcquireFirst is Acquire, except that the request waits ahead of every
// request made with Acquire or AcquireAhead (and behind earlier AcquireFirst
// requests). It does not take a slot away from anyone: it gets the next one
// that is freed.
func (s *Scheduler) AcquireFirst(ctx context.Context, owner string) (*Slot, error) {
	return s.acquire(ctx, owner, true, 0)
}

// before reports whether w is served before v, which was queued earlier.
func (w *waiter) before(v *waiter) bool {
	if w.first != v.first {
		return w.first
	}
	return w.rank.Before(v.rank)
}

func (s *Scheduler) acquire(ctx context.Context, owner string, first bool, headStart time.Duration) (*Slot, error) {
	w := &waiter{owner: owner, first: first, ch: make(chan int, 1)}
	s.mu.Lock()
	// The time is read under the lock, so that requests with the same head
	// start (none, by default) keep the order in which they got here.
	w.since = time.Now()
	w.rank = w.since.Add(-headStart)
	i := len(s.queue)
	for i > 0 && w.before(s.queue[i-1]) {
		i--
	}
	s.queue = slices.Insert(s.queue, i, w)
	s.grantLocked()
	s.mu.Unlock()

	select {
	case id := <-w.ch:
		return &Slot{ID: id, s: s}, nil
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, q := range s.queue {
			if q == w {
				s.queue = append(s.queue[:i], s.queue[i+1:]...)
				return nil, ctx.Err()
			}
		}
		// Granted while we were giving up: hand the slot back.
		id := <-w.ch
		s.held[id] = false
		s.grantLocked()
		return nil, ctx.Err()
	}
}

// Release gives the slot back.
func (sl *Slot) Release() {
	sl.once.Do(func() {
		sl.s.mu.Lock()
		sl.s.held[sl.ID] = false
		sl.s.grantLocked()
		sl.s.mu.Unlock()
	})
}

func (s *Scheduler) grantLocked() {
	for len(s.queue) > 0 && s.freeLocked() > 0 {
		id := -1
		for i, h := range s.held {
			if !h {
				id = i
				break
			}
		}
		if id < 0 {
			return
		}
		w := s.queue[0]
		s.queue = s.queue[1:]
		s.held[id] = true
		w.ch <- id
	}
}

func (s *Scheduler) freeLocked() int {
	n := s.max - s.foreignCount
	for _, h := range s.held {
		if h {
			n--
		}
	}
	return n
}

// Refresh re-counts foreign VMs now and grants slots that became free.
func (s *Scheduler) Refresh(ctx context.Context) {
	if s.foreign == nil {
		return
	}
	n, err := s.foreign(ctx)
	if err != nil {
		s.log.Warn("could not count VMs not managed by tasuki", "error", err)
		return
	}
	s.mu.Lock()
	if n != s.foreignCount {
		s.log.Info("VMs not managed by tasuki changed", "running", n)
	}
	s.foreignCount = n
	s.grantLocked()
	s.mu.Unlock()
}

// Run refreshes the foreign VM count every interval until ctx ends.
func (s *Scheduler) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		s.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Status is a snapshot for `tasuki status`.
type Status struct {
	Max     int       `json:"max"`
	Held    []int     `json:"held"`
	Foreign int       `json:"foreign"`
	Waiting []Waiting `json:"waiting"` // the next to be served first
}

// Waiting is one queued slot request.
type Waiting struct {
	Owner string    `json:"owner"`
	Since time.Time `json:"since"`
}

// Snapshot returns the current state.
func (s *Scheduler) Snapshot() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Max: s.max, Foreign: s.foreignCount, Held: []int{}, Waiting: []Waiting{}}
	for i, h := range s.held {
		if h {
			st.Held = append(st.Held, i)
		}
	}
	for _, w := range s.queue {
		st.Waiting = append(st.Waiting, Waiting{Owner: w.owner, Since: w.since})
	}
	return st
}
