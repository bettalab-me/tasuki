package scheduler

import (
	"context"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func acquireAsync(s *Scheduler, ctx context.Context, owner string) <-chan *Slot {
	ch := make(chan *Slot, 1)
	go func() {
		sl, err := s.Acquire(ctx, owner)
		if err != nil {
			close(ch)
			return
		}
		ch <- sl
	}()
	return ch
}

func waitQueued(t *testing.T, s *Scheduler, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(s.Snapshot().Waiting) != n {
		if time.Now().After(deadline) {
			t.Fatalf("want %d waiting, have %+v", n, s.Snapshot())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCapacityAndFIFO(t *testing.T) {
	s := New(2, nil, nil)
	ctx := context.Background()
	a, _ := s.Acquire(ctx, "a")
	b, _ := s.Acquire(ctx, "b")
	if a.ID == b.ID {
		t.Fatal("same slot handed out twice")
	}

	c := acquireAsync(s, ctx, "c")
	waitQueued(t, s, 1)
	d := acquireAsync(s, ctx, "d")
	waitQueued(t, s, 2)

	b.Release()
	got := <-c
	if got.ID != b.ID {
		t.Fatalf("c got slot %d, want %d", got.ID, b.ID)
	}
	select {
	case <-d:
		t.Fatal("d must still wait")
	case <-time.After(20 * time.Millisecond):
	}
	b.Release() // double release is a no-op
	if n := len(s.Snapshot().Held); n != 2 {
		t.Fatalf("held = %d after double release", n)
	}
	a.Release()
	if got := <-d; got.ID != a.ID {
		t.Fatalf("d got %d", got.ID)
	}
}

func TestCancelWhileWaiting(t *testing.T) {
	s := New(1, nil, nil)
	held, _ := s.Acquire(context.Background(), "a")
	ctx, cancel := context.WithCancel(context.Background())
	ch := acquireAsync(s, ctx, "b")
	waitQueued(t, s, 1)
	cancel()
	if sl, ok := <-ch; ok {
		t.Fatalf("cancelled acquire got slot %v", sl)
	}
	waitQueued(t, s, 0)
	held.Release()
	if sl, err := s.Acquire(context.Background(), "c"); err != nil || sl.ID != 0 {
		t.Fatalf("slot not free after cancel: %v %v", sl, err)
	}
}

func TestForeignVMsReduceCapacity(t *testing.T) {
	foreign := 1
	s := New(2, func(context.Context) (int, error) { return foreign, nil }, nil)
	s.Refresh(context.Background())
	a, _ := s.Acquire(context.Background(), "a")
	ch := acquireAsync(s, context.Background(), "b")
	waitQueued(t, s, 1)

	foreign = 0
	s.Refresh(context.Background())
	sl := <-ch
	if sl == nil || sl.ID == a.ID {
		t.Fatalf("expected a second slot once the foreign VM stopped, got %v", sl)
	}
}

// queued is the owners of the waiting requests, the next to be served first.
func queued(s *Scheduler) []string {
	out := []string{}
	for _, w := range s.Snapshot().Waiting {
		out = append(out, w.Owner)
	}
	return out
}

// Without head starts, the queue is what it was before there were any:
// first come, first served, also for requests of the same instant, and
// whatever leaves it in between.
func TestWithoutHeadStartsFirstComeFirstServed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(1, nil, nil)
		held, _ := s.Acquire(context.Background(), "running")
		rnd := rand.New(rand.NewPCG(1, 2))
		var want, served []string
		stop := map[string]context.CancelFunc{}
		for i := range 60 {
			owner := strconv.Itoa(i)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			stop[owner] = cancel
			go func() {
				// As a pool with no head_start asks, and as a build does.
				ask := func() (*Slot, error) { return s.AcquireAhead(ctx, owner, 0) }
				if i%2 == 0 {
					ask = func() (*Slot, error) { return s.Acquire(ctx, owner) }
				}
				if sl, err := ask(); err == nil {
					served = append(served, owner) // one at a time: one slot
					sl.Release()
				}
			}()
			synctest.Wait()
			want = append(want, owner)
			if rnd.IntN(3) == 0 {
				time.Sleep(time.Duration(rnd.IntN(3000)) * time.Second)
			}
			if rnd.IntN(4) == 0 {
				gone := rnd.IntN(len(want))
				stop[want[gone]]()
				synctest.Wait()
				want = slices.Delete(want, gone, gone+1)
			}
			if got := queued(s); !slices.Equal(got, want) {
				t.Fatalf("queue %v, want %v", got, want)
			}
		}
		held.Release()
		synctest.Wait()
		if !slices.Equal(served, want) {
			t.Fatalf("served %v, want %v", served, want)
		}
	})
}

func TestHeadStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const head = 15 * time.Minute
		s := New(1, nil, nil)
		held, _ := s.Acquire(context.Background(), "running")
		var served []string
		ask := func(owner string, d time.Duration) context.CancelFunc {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			go func() {
				if sl, err := s.AcquireAhead(ctx, owner, d); err == nil {
					served = append(served, owner)
					sl.Release()
				}
			}()
			synctest.Wait()
			return cancel
		}
		want := func(owners ...string) {
			t.Helper()
			if got := queued(s); !slices.Equal(got, owners) {
				t.Fatalf("queue %v, want %v", got, owners)
			}
		}

		ask("old", 0)
		time.Sleep(head + time.Second)
		ask("new", 0)
		ask("fast 1", head) // passes new, which came less than head before; not old
		time.Sleep(time.Second)
		ask("fast 2", head) // in order of arrival among themselves
		want("old", "fast 1", "fast 2", "new")

		// However many come, new is passed only by those of the head start
		// after it.
		time.Sleep(head)
		ask("fast 3", head)
		ask("newer", 0)
		cancel := ask("fast 4", head)
		want("old", "fast 1", "fast 2", "new", "fast 3", "fast 4", "newer")

		// The slot in use stays in use, and who gives up leaves the queue.
		if n := len(s.Snapshot().Held); n != 1 {
			t.Fatalf("%d slots in use", n)
		}
		cancel()
		synctest.Wait()
		want("old", "fast 1", "fast 2", "new", "fast 3", "newer")

		held.Release()
		synctest.Wait()
		if w := []string{"old", "fast 1", "fast 2", "new", "fast 3", "newer"}; !slices.Equal(served, w) {
			t.Fatalf("served %v, want %v", served, w)
		}
	})
}

// A favoured pool that never stops asking does not keep another one waiting
// for longer than what arrives within its head start takes.
func TestHeadStartStarvesNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const head, job = 15 * time.Minute, 10 * time.Minute
		s := New(1, nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		for range 3 { // three requests always waiting or running: more than one slot can serve
			go func() {
				for {
					sl, err := s.AcquireAhead(ctx, "greedy", head)
					if err != nil {
						return
					}
					select {
					case <-time.After(job):
					case <-ctx.Done():
					}
					sl.Release()
				}
			}()
		}
		synctest.Wait()
		time.Sleep(3 * time.Hour)
		start := time.Now()
		day, stop := context.WithTimeout(ctx, 24*time.Hour)
		defer stop()
		sl, err := s.Acquire(day, "modest")
		if err != nil {
			t.Fatal("still waiting after a day")
		}
		// Those before it, those that came within the head start, and the
		// one that runs.
		if waited := time.Since(start); waited > head+3*job {
			t.Errorf("waited %s", waited)
		}
		sl.Release()
	})
}

func acquireFirstAsync(s *Scheduler, ctx context.Context, owner string) <-chan *Slot {
	ch := make(chan *Slot, 1)
	go func() {
		sl, err := s.AcquireFirst(ctx, owner)
		if err != nil {
			close(ch)
			return
		}
		ch <- sl
	}()
	return ch
}

func TestAcquireFirstGoesAhead(t *testing.T) {
	s := New(1, nil, nil)
	ctx := context.Background()
	held, _ := s.Acquire(ctx, "job")

	job := acquireAsync(s, ctx, "job2")
	waitQueued(t, s, 1)
	hold := acquireFirstAsync(s, ctx, "hold:a")
	waitQueued(t, s, 2)
	hold2 := acquireFirstAsync(s, ctx, "hold:b")
	waitQueued(t, s, 3)

	want := []string{"hold:a", "hold:b", "job2"}
	for i, w := range s.Snapshot().Waiting {
		if w.Owner != want[i] {
			t.Fatalf("queue = %+v, want order %v", s.Snapshot().Waiting, want)
		}
	}

	// A held slot is not taken away: nothing is granted until it is freed.
	select {
	case <-hold:
		t.Fatal("AcquireFirst must not preempt a held slot")
	case <-time.After(20 * time.Millisecond):
	}
	held.Release()
	a := <-hold
	a.Release()
	b := <-hold2
	select {
	case <-job:
		t.Fatal("job2 must wait behind both holds")
	case <-time.After(20 * time.Millisecond):
	}
	b.Release()
	if sl := <-job; sl == nil {
		t.Fatal("job2 got no slot")
	}
}

func TestAcquireFirstFreeSlotAtOnce(t *testing.T) {
	s := New(2, nil, nil)
	ctx := context.Background()
	_, _ = s.Acquire(ctx, "job")
	sl, err := s.AcquireFirst(ctx, "hold:a")
	if err != nil || sl == nil {
		t.Fatalf("free slot not granted: %v", err)
	}
}

// A hold goes ahead of jobs with a head start too, whether they were there
// before it or come while it waits.
func TestHoldGoesAheadOfHeadStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(1, nil, nil)
		ctx := context.Background()
		held, _ := s.Acquire(ctx, "running")
		var served []string
		ask := func(owner string, acquire func() (*Slot, error)) {
			go func() {
				if sl, err := acquire(); err == nil {
					served = append(served, owner)
					sl.Release()
				}
			}()
			synctest.Wait()
			time.Sleep(time.Second)
		}
		ahead := func(owner string) {
			ask(owner, func() (*Slot, error) { return s.AcquireAhead(ctx, owner, 2*time.Hour) })
		}
		hold := func(owner string) {
			ask(owner, func() (*Slot, error) { return s.AcquireFirst(ctx, owner) })
		}

		ask("job", func() (*Slot, error) { return s.Acquire(ctx, "job") })
		ahead("fast 1")
		hold("hold:a")
		ahead("fast 2")
		hold("hold:b")

		want := []string{"hold:a", "hold:b", "fast 1", "fast 2", "job"}
		if got := queued(s); !slices.Equal(got, want) {
			t.Fatalf("queue %v, want %v", got, want)
		}
		held.Release()
		synctest.Wait()
		if !slices.Equal(served, want) {
			t.Fatalf("served %v, want %v", served, want)
		}
	})
}

// Holds that come and go leave the jobs' order among themselves as it is
// without them: by arrival minus head start.
func TestHoldsLeaveTheJobsOrderAlone(t *testing.T) {
	type request struct {
		owner string
		hold  bool
		rank  time.Time
		stop  context.CancelFunc
	}
	for seed := range uint64(20) {
		synctest.Test(t, func(t *testing.T) {
			rnd := rand.New(rand.NewPCG(seed, 3))
			s := New(1, nil, nil)
			running, _ := s.Acquire(context.Background(), "running")
			var waiting []request // in order of arrival
			var served []string
			// The order wanted, written down another way than the scheduler's.
			order := func() []string {
				var holds, jobs []request
				for _, r := range waiting {
					if r.hold {
						holds = append(holds, r)
					} else {
						jobs = append(jobs, r)
					}
				}
				slices.SortStableFunc(jobs, func(a, b request) int { return a.rank.Compare(b.rank) })
				out := []string{}
				for _, r := range append(holds, jobs...) {
					out = append(out, r.owner)
				}
				return out
			}
			for i := range 80 {
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				r := request{owner: strconv.Itoa(i), hold: rnd.IntN(4) == 0, stop: cancel}
				head := []time.Duration{0, 5 * time.Minute, 15 * time.Minute}[rnd.IntN(3)]
				r.rank = time.Now().Add(-head)
				go func() {
					var sl *Slot
					var err error
					if r.hold {
						sl, err = s.AcquireFirst(ctx, r.owner)
					} else {
						sl, err = s.AcquireAhead(ctx, r.owner, head)
					}
					if err == nil {
						served = append(served, r.owner)
						sl.Release()
					}
				}()
				synctest.Wait()
				waiting = append(waiting, r)
				if rnd.IntN(3) > 0 { // else: the next one at the same instant
					time.Sleep(time.Duration(rnd.IntN(600)) * time.Second)
				}
				if rnd.IntN(4) == 0 {
					gone := rnd.IntN(len(waiting))
					waiting[gone].stop()
					synctest.Wait()
					waiting = slices.Delete(waiting, gone, gone+1)
				}
				if got, want := queued(s), order(); !slices.Equal(got, want) {
					t.Fatalf("seed %d: queue %v, want %v", seed, got, want)
				}
			}
			want := order()
			running.Release()
			synctest.Wait()
			if !slices.Equal(served, want) {
				t.Fatalf("seed %d: served %v, want %v", seed, served, want)
			}
		})
	}
}
