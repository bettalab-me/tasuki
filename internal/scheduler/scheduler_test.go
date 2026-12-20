package scheduler

import (
	"context"
	"testing"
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
