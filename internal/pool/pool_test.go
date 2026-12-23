package pool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"

	"github.com/bettalab-me/tasuki/internal/config"
	"github.com/bettalab-me/tasuki/internal/guest"
	"github.com/bettalab-me/tasuki/internal/machine"
	"github.com/bettalab-me/tasuki/internal/scheduler"
)

// --- fakes ---

type fakeAPI struct {
	nextID  atomic.Int64
	mu      sync.Mutex
	removed []int64        // via the janitor after teardown
	deregd  []int64        // direct RemoveRunner calls (retiring idle runners)
	hasJob  map[int64]bool // RemoveRunner answers "job still running"
	jitErr  error
}

func (a *fakeAPI) RemoveRunner(_ context.Context, id int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hasJob[id] {
		return fmt.Errorf("bad request: %w", scaleset.JobStillRunningError)
	}
	a.deregd = append(a.deregd, id)
	return nil
}

func (a *fakeAPI) totalRemovals() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.removed) + len(a.deregd)
}

func (a *fakeAPI) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	if a.jitErr != nil {
		return nil, a.jitErr
	}
	id := a.nextID.Add(1)
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: int(id), Name: s.Name},
		EncodedJITConfig: "secret-jit-" + s.Name,
	}, nil
}

func (a *fakeAPI) Remove(_ context.Context, id int64, _ string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.removed = append(a.removed, id)
}

func (a *fakeAPI) removedCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.removed)
}

type fakeLauncher struct {
	mu       sync.Mutex
	failNext int           // fail this many boots
	hold     chan struct{} // if set, Boot waits until it is closed
	booted   chan *fakeMachine
	live     atomic.Int32 // machines booted and not destroyed
	maxLive  atomic.Int32
	// listen controls whether machines report "Listening for Jobs".
	noListen bool
}

func newLauncher() *fakeLauncher { return &fakeLauncher{booted: make(chan *fakeMachine, 16)} }

func (l *fakeLauncher) Boot(ctx context.Context, spec machine.Spec) (machine.Machine, error) {
	l.mu.Lock()
	fail := l.failNext > 0
	if fail {
		l.failNext--
	}
	l.mu.Unlock()
	if fail {
		return nil, errors.New("boot failed (test)")
	}
	if l.hold != nil {
		select {
		case <-l.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	n := l.live.Add(1)
	for {
		m := l.maxLive.Load()
		if n <= m || l.maxLive.CompareAndSwap(m, n) {
			break
		}
	}
	m := &fakeMachine{l: l, spec: spec, exit: make(chan error, 1), destroyed: make(chan struct{})}
	l.booted <- m
	return m, nil
}

type fakeMachine struct {
	l         *fakeLauncher
	spec      machine.Spec
	exit      chan error // send to make the runner exit
	jit       string
	once      sync.Once
	destroyed chan struct{}
}

func (m *fakeMachine) Name() string { return m.spec.Name }

func (m *fakeMachine) RunRunner(ctx context.Context, jit string, ev guest.RunnerEvents) error {
	m.jit = jit
	if !m.l.noListen {
		ev.Listening()
	}
	select {
	case err := <-m.exit:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *fakeMachine) Exec(context.Context, string, io.Reader, io.Writer) error { return nil }

func (m *fakeMachine) PowerOff(context.Context) error { return nil }

func (m *fakeMachine) Destroy(context.Context) error {
	m.once.Do(func() {
		m.l.live.Add(-1)
		close(m.destroyed)
	})
	return nil
}

// --- helpers ---

func testHost() config.Host {
	d := func(v time.Duration) config.Duration { return config.Duration{Duration: v} }
	return config.Host{
		MaxMacOSVMs: 2, VMNamePrefix: "tasuki",
		CloneTimeout: d(time.Second), BootTimeout: d(time.Second),
		RunnerStartTimeout: d(time.Second), IdleTimeout: d(time.Minute), TeardownTimeout: d(time.Second),
	}
}

func newTestPool(t *testing.T, name string, sched *scheduler.Scheduler, l *fakeLauncher, api *fakeAPI, mod func(*Options)) *Pool {
	t.Helper()
	o := Options{
		Pool:        config.Pool{Name: name, Image: "img", MaxRunners: 2, MaxJobDuration: config.Duration{Duration: time.Hour}},
		Host:        testHost(),
		ScaleSetID:  7,
		API:         api,
		Remover:     api,
		Scheduler:   sched,
		Launcher:    l,
		Log:         slog.New(slog.DiscardHandler),
		BackoffBase: 50 * time.Millisecond,
		ExitTimeout: time.Second,
		IdleGrace:   30 * time.Millisecond,

		SurplusGrace: 10 * time.Millisecond,
	}
	if mod != nil {
		mod(&o)
	}
	p := New(o)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	return p
}

func stats(assigned int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}}
}

func scale(t *testing.T, p *Pool, msg *scaleset.RunnerScaleSetMessage) {
	t.Helper()
	if err := p.Scale(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitBoot(t *testing.T, l *fakeLauncher) *fakeMachine {
	t.Helper()
	select {
	case m := <-l.booted:
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("no VM was booted")
		return nil
	}
}

func runnerState(p *Pool, name string) State {
	for _, r := range p.Snapshot().Runners {
		if r.Name == name {
			return r.State
		}
	}
	return ""
}

// --- tests ---

func TestJobLifecycle(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, nil)

	scale(t, p, stats(1))
	m := waitBoot(t, l)
	eventually(t, "runner idle", func() bool { return runnerState(p, m.Name()) == StateIdle })
	if m.jit != "secret-jit-"+m.Name() {
		t.Fatalf("runner got JIT %q", m.jit)
	}

	scale(t, p, &scaleset.RunnerScaleSetMessage{
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: m.Name(),
			JobMessageBase: scaleset.JobMessageBase{JobDisplayName: "build", RepositoryName: "app", OwnerName: "org"}}},
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1, TotalRunningJobs: 1},
	})
	if s := runnerState(p, m.Name()); s != StateBusy {
		t.Fatalf("state %q, want busy", s)
	}
	scale(t, p, &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: m.Name(), Result: "succeeded"}},
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
	})
	m.exit <- nil // the ephemeral runner exits after its job

	<-m.destroyed
	eventually(t, "runner forgotten", func() bool { return p.ActiveVMs() == 0 })
	eventually(t, "slot released", func() bool { return len(sched.Snapshot().Held) == 0 })
	if api.removedCount() != 1 {
		t.Fatalf("RemoveRunner calls = %d, want 1", api.removedCount())
	}
	select {
	case m := <-l.booted:
		t.Fatalf("unexpected extra VM %s", m.Name())
	case <-time.After(50 * time.Millisecond):
	}
}

func TestScaleUpToMaxRunners(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, func(o *Options) { o.Pool.MaxRunners = 2 })
	scale(t, p, stats(5))
	waitBoot(t, l)
	waitBoot(t, l)
	time.Sleep(30 * time.Millisecond)
	if n := p.ActiveVMs(); n != 2 {
		t.Fatalf("active = %d, want 2 (max_runners)", n)
	}
}

func TestCancelWaitingWhenJobGoesAway(t *testing.T) {
	sched := scheduler.New(1, nil, nil)
	busy, _ := sched.Acquire(context.Background(), "someone else")
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, nil)

	scale(t, p, stats(1))
	eventually(t, "runner waiting for slot", func() bool { return len(sched.Snapshot().Waiting) == 1 })
	scale(t, p, stats(0)) // job cancelled on GitHub
	eventually(t, "waiting runner cancelled", func() bool { return p.ActiveVMs() == 0 })
	busy.Release()
	select {
	case m := <-l.booted:
		t.Fatalf("VM %s booted for a cancelled job", m.Name())
	case <-time.After(50 * time.Millisecond):
	}
}

// GitHub takes back a job that no runner picked up within 5 minutes and
// assigns it again a moment later. takeBack is that, for one of n jobs.
func takeBack(t *testing.T, p *Pool, n int) {
	t.Helper()
	scale(t, p, stats(n-1))
	synctest.Wait()
	time.Sleep(700 * time.Millisecond)
	scale(t, p, stats(n))
	synctest.Wait()
}

func withSurplusGrace(o *Options) { o.SurplusGrace = 5 * time.Second }

func TestJobTakenBackKeepsItsPlaceInTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sched := scheduler.New(1, nil, nil)
		busy, _ := sched.Acquire(context.Background(), "someone else")
		l := newLauncher()
		first := newTestPool(t, "first", sched, l, &fakeAPI{}, withSurplusGrace)
		second := newTestPool(t, "second", sched, l, &fakeAPI{}, withSurplusGrace)
		scale(t, first, stats(1))
		synctest.Wait()
		asked := time.Now()
		time.Sleep(time.Minute)
		scale(t, second, stats(1))
		synctest.Wait()

		for range 3 {
			time.Sleep(4 * time.Minute)
			takeBack(t, first, 1)
			takeBack(t, second, 1)
		}
		time.Sleep(time.Minute) // nothing is stopped later, either

		w := sched.Snapshot().Waiting
		if len(w) != 2 || w[0].Owner != "first" || w[1].Owner != "second" {
			t.Fatalf("queue %+v, want first, second", w)
		}
		if !w[0].Since.Equal(asked) {
			t.Errorf("the first job waits since %s, want %s", w[0].Since, asked)
		}
		busy.Release()
		if m := waitBoot(t, l); !strings.HasPrefix(m.Name(), "tasuki-first-") {
			t.Errorf("%s was booted, want the first pool's VM", m.Name())
		}
	})
}

func TestJobTakenBackWhileItsVMBoots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLauncher()
		l.hold = make(chan struct{})
		p := newTestPool(t, "macos", scheduler.New(1, nil, nil), l, &fakeAPI{}, withSurplusGrace)
		scale(t, p, stats(1))
		synctest.Wait()
		name := p.Snapshot().Runners[0].Name
		if s := runnerState(p, name); s != StateBooting {
			t.Fatalf("state %q, want booting", s)
		}
		takeBack(t, p, 1)
		time.Sleep(time.Minute)
		close(l.hold)
		if m := waitBoot(t, l); m.Name() != name {
			t.Errorf("%s was booted, want %s", m.Name(), name)
		}
	})
}

// Of two waiting jobs, one is cancelled for good and one comes back: one
// runner goes, after the grace, and the longest-waiting one stays.
func TestCancelledAndTakenBackAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sched := scheduler.New(1, nil, nil)
		busy, _ := sched.Acquire(context.Background(), "someone else")
		defer busy.Release()
		p := newTestPool(t, "macos", sched, newLauncher(), &fakeAPI{}, withSurplusGrace)
		scale(t, p, stats(1))
		synctest.Wait()
		asked := time.Now()
		time.Sleep(time.Minute)
		scale(t, p, stats(2))
		synctest.Wait()

		scale(t, p, stats(1)) // cancelled
		time.Sleep(3 * time.Second)
		takeBack(t, p, 1) // the other one, while the first is not due yet
		if n := len(sched.Snapshot().Waiting); n != 2 {
			t.Fatalf("%d waiting before the grace is over, want 2", n)
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		w := sched.Snapshot().Waiting
		if len(w) != 1 || !w[0].Since.Equal(asked) {
			t.Fatalf("queue %+v, want only the one waiting since %s", w, asked)
		}
	})
}

func TestSurplusIsStoppedAfterTheGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sched := scheduler.New(1, nil, nil)
		busy, _ := sched.Acquire(context.Background(), "someone else")
		defer busy.Release()
		p := newTestPool(t, "macos", sched, newLauncher(), &fakeAPI{}, withSurplusGrace)
		waiting := func() int { synctest.Wait(); return len(sched.Snapshot().Waiting) }

		scale(t, p, stats(1))
		scale(t, p, stats(0)) // no further message comes
		time.Sleep(5*time.Second - time.Millisecond)
		if n := waiting(); n != 1 {
			t.Fatalf("%d waiting before the grace is over, want 1", n)
		}
		time.Sleep(time.Millisecond)
		if n := waiting(); n != 0 {
			t.Fatalf("%d waiting after the grace, want 0", n)
		}

		// Draining does not wait for it.
		scale(t, p, stats(1))
		if n := waiting(); n != 1 {
			t.Fatalf("%d waiting, want 1", n)
		}
		p.SetDraining(true)
		if n := waiting(); n != 0 {
			t.Fatalf("%d waiting while draining, want 0", n)
		}
	})
}

func TestBootFailureBacksOffAndRetries(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	l.failNext = 1
	p := newTestPool(t, "macos", sched, l, api, func(o *Options) { o.BackoffBase = 300 * time.Millisecond })

	start := time.Now()
	scale(t, p, stats(1))
	eventually(t, "failure recorded", func() bool { return p.Snapshot().Failures == 1 })
	if st := p.Snapshot(); st.LastError == "" || st.BackoffUntil == nil {
		t.Fatalf("status after failure: %+v", st)
	}
	m := waitBoot(t, l) // the retry
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("retried after %v, expected the 300ms backoff", d)
	}
	eventually(t, "runner idle", func() bool { return runnerState(p, m.Name()) == StateIdle })
	if p.Snapshot().Failures != 0 {
		t.Fatal("failure count should reset once a runner connects")
	}
	if len(sched.Snapshot().Held) != 1 {
		t.Fatal("the failed boot must have released its slot")
	}
}

func TestRunnerThatNeverConnectsCountsAsFailure(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	l.noListen = true
	p := newTestPool(t, "macos", sched, l, api, func(o *Options) {
		o.Host.RunnerStartTimeout = config.Duration{Duration: 30 * time.Millisecond}
		o.BackoffBase = time.Hour
	})
	scale(t, p, stats(1))
	m := waitBoot(t, l)
	<-m.destroyed
	eventually(t, "failure recorded", func() bool { return p.Snapshot().Failures == 1 })
	if api.removedCount() != 1 {
		t.Fatal("the unused runner registration must be removed")
	}
}

func TestIdleTimeout(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, func(o *Options) {
		o.Host.IdleTimeout = config.Duration{Duration: 30 * time.Millisecond}
	})
	scale(t, p, stats(1))
	m := waitBoot(t, l)
	// Pretend the job was cancelled after the runner connected: stats are
	// stale (still 1), but no job ever starts.
	<-m.destroyed
	eventually(t, "idle runner deregistered", func() bool { return api.totalRemovals() == 1 })
	if p.Snapshot().Failures != 0 {
		t.Fatal("an idle timeout is not a failure")
	}
}

func TestMinIdleKeepsStandbyRunner(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, func(o *Options) {
		o.Pool.MinIdle = 1
		o.Host.IdleTimeout = config.Duration{Duration: 20 * time.Millisecond}
	})
	scale(t, p, stats(0))
	m := waitBoot(t, l)
	time.Sleep(100 * time.Millisecond)
	select {
	case <-m.destroyed:
		t.Fatal("standby runner was removed by the idle timeout")
	default:
	}
}

func TestJobTimeoutStopsVM(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, nil)
	scale(t, p, stats(1))
	m := waitBoot(t, l)
	eventually(t, "runner idle", func() bool { return runnerState(p, m.Name()) == StateIdle })

	// Shorten the job limit for this runner by re-arming with a tiny value.
	p.mu.Lock()
	r := p.runners[m.Name()]
	p.markBusyLocked(r, "long job", "org/app")
	p.armLocked(r, 20*time.Millisecond, func() { r.cancel(errJobTimeout) })
	p.mu.Unlock()
	<-m.destroyed
}

func TestHostCapAcrossPools(t *testing.T) {
	sched := scheduler.New(1, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	a := newTestPool(t, "a", sched, l, api, nil)
	b := newTestPool(t, "b", sched, l, api, nil)

	scale(t, a, stats(1))
	m1 := waitBoot(t, l)
	scale(t, b, stats(1))
	eventually(t, "pool b waits for the slot", func() bool { return len(sched.Snapshot().Waiting) == 1 })
	select {
	case m := <-l.booted:
		t.Fatalf("second VM %s booted beyond the host cap", m.Name())
	case <-time.After(30 * time.Millisecond):
	}

	scale(t, a, &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: m1.Name(), Result: "succeeded"}},
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
	})
	m1.exit <- nil
	m2 := waitBoot(t, l)
	if m2.spec.Name == m1.spec.Name || m2.spec.Slot != m1.spec.Slot {
		t.Fatalf("second VM: %+v", m2.spec)
	}
	if l.maxLive.Load() != 1 {
		t.Fatalf("up to %d VMs ran at once, cap is 1", l.maxLive.Load())
	}
}

func TestDrainAndResume(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, nil)
	p.SetDraining(true)
	scale(t, p, stats(1))
	select {
	case m := <-l.booted:
		t.Fatalf("VM %s booted while draining", m.Name())
	case <-time.After(30 * time.Millisecond):
	}
	p.SetDraining(false)
	waitBoot(t, l)
}

func TestShutdownStopsBusyVMs(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, nil)
	scale(t, p, stats(1))
	m := waitBoot(t, l)
	eventually(t, "runner idle", func() bool { return runnerState(p, m.Name()) == StateIdle })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	<-m.destroyed
	if p.ActiveVMs() != 0 || len(sched.Snapshot().Held) != 0 {
		t.Fatal("shutdown left runners or slots behind")
	}
	scale(t, p, stats(1)) // ignored after shutdown
	if p.ActiveVMs() != 0 {
		t.Fatal("runner started after shutdown")
	}
}

func TestSurplusIdleRunnerStoppedAfterGrace(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, func(o *Options) { o.IdleGrace = 300 * time.Millisecond })
	scale(t, p, stats(1))
	m := waitBoot(t, l)
	eventually(t, "runner idle", func() bool { return runnerState(p, m.Name()) == StateIdle })

	scale(t, p, stats(0)) // job cancelled right away: still within the grace
	if s := runnerState(p, m.Name()); s != StateIdle {
		t.Fatalf("runner idle for less than the grace was stopped (state %q)", s)
	}
	time.Sleep(350 * time.Millisecond)
	scale(t, p, nil) // a long poll ended without messages
	<-m.destroyed
	if p.Snapshot().Failures != 0 {
		t.Fatal("stopping a surplus runner is not a failure")
	}
}

func TestBusyRunnerSurvivesSurplus(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, nil)
	scale(t, p, stats(1))
	m := waitBoot(t, l)
	eventually(t, "runner idle", func() bool { return runnerState(p, m.Name()) == StateIdle })
	p.mu.Lock()
	p.markBusyLocked(p.runners[m.Name()], "build", "")
	p.mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	scale(t, p, stats(0)) // stale statistics must never stop a busy runner
	select {
	case <-m.destroyed:
		t.Fatal("busy runner was stopped")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestDrainStopsIdleButNotBusy(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, nil)
	scale(t, p, stats(2))
	a, b := waitBoot(t, l), waitBoot(t, l)
	eventually(t, "both idle", func() bool {
		return runnerState(p, a.Name()) == StateIdle && runnerState(p, b.Name()) == StateIdle
	})
	p.mu.Lock()
	p.markBusyLocked(p.runners[a.Name()], "build", "")
	p.mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	p.SetDraining(true)
	<-b.destroyed
	select {
	case <-a.destroyed:
		t.Fatal("drain stopped a busy runner")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestIdleRunnerThatGotAJobIsKept(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{hasJob: map[int64]bool{}}
	p := newTestPool(t, "macos", sched, l, api, nil)
	scale(t, p, stats(1))
	m := waitBoot(t, l)
	eventually(t, "runner idle", func() bool { return runnerState(p, m.Name()) == StateIdle })
	// GitHub hands the runner a job at the same moment the statistics (taken
	// earlier) say nothing is assigned.
	api.mu.Lock()
	api.hasJob[1] = true
	api.mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	scale(t, p, stats(0))
	eventually(t, "runner kept as busy", func() bool { return runnerState(p, m.Name()) == StateBusy })
	select {
	case <-m.destroyed:
		t.Fatal("a runner with a job was stopped")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestLateJobCompletedDoesNotBootAnotherVM(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "macos", sched, l, api, nil)
	scale(t, p, stats(1))
	m := waitBoot(t, l)
	eventually(t, "runner idle", func() bool { return runnerState(p, m.Name()) == StateIdle })
	p.mu.Lock()
	p.markBusyLocked(p.runners[m.Name()], "build", "") // "Running job" printed
	p.mu.Unlock()
	m.exit <- nil // job done, runner gone; JobCompleted has not arrived yet
	<-m.destroyed
	eventually(t, "runner forgotten", func() bool { return p.ActiveVMs() == 0 })
	select {
	case m2 := <-l.booted:
		t.Fatalf("booted %s for a job that already ran", m2.Name())
	case <-time.After(50 * time.Millisecond):
	}
}

func TestNoVMsUntilThePoolHasAnImage(t *testing.T) {
	sched := scheduler.New(2, nil, nil)
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "recipe", sched, l, api, func(o *Options) { o.Pool.Image = "" })

	scale(t, p, stats(1))
	time.Sleep(50 * time.Millisecond)
	if n := len(p.Snapshot().Runners); n != 0 {
		t.Fatalf("%d runners started without an image", n)
	}

	pc := p.o.Pool
	pc.Image = "built-image"
	pc.Name = "ignored"
	p.Update(pc)
	m := waitBoot(t, l)
	if m.spec.Image != "built-image" {
		t.Errorf("booted image %q", m.spec.Image)
	}
	if p.Name() != "recipe" {
		t.Errorf("Update renamed the pool to %q", p.Name())
	}
}

func TestImageIsReadWhenTheSlotIsGranted(t *testing.T) {
	sched := scheduler.New(1, nil, nil)
	held, err := sched.Acquire(context.Background(), "someone else")
	if err != nil {
		t.Fatal(err)
	}
	l, api := newLauncher(), &fakeAPI{}
	p := newTestPool(t, "recipe", sched, l, api, func(o *Options) { o.Pool.Image = "old" })
	scale(t, p, stats(1))
	eventually(t, "runner waits for a slot", func() bool {
		rs := p.Snapshot().Runners
		return len(rs) == 1 && rs[0].State == StateWaiting
	})
	pc := p.o.Pool
	pc.Image = "new"
	p.Update(pc)
	held.Release()
	if m := waitBoot(t, l); m.spec.Image != "new" {
		t.Errorf("booted image %q, want the image set while waiting", m.spec.Image)
	}
}

func TestHeadStartPassesWhatCameShortlyBefore(t *testing.T) {
	for _, tc := range []struct {
		name string
		head time.Duration
		want string
	}{
		{"without a head start, first come, first served", 0, "first"},
		{"with one", time.Hour, "second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := scheduler.New(1, nil, nil)
			held, err := sched.Acquire(context.Background(), "someone else")
			if err != nil {
				t.Fatal(err)
			}
			l := newLauncher()
			first := newTestPool(t, "first", sched, l, &fakeAPI{}, func(o *Options) { o.Pool.Image = "first" })
			second := newTestPool(t, "second", sched, l, &fakeAPI{}, func(o *Options) {
				o.Pool.Image = "second"
				o.Pool.HeadStart = config.Duration{Duration: tc.head}
			})
			scale(t, first, stats(1))
			eventually(t, "the first pool waits", func() bool { return len(sched.Snapshot().Waiting) == 1 })
			scale(t, second, stats(1))
			eventually(t, "both pools wait", func() bool { return len(sched.Snapshot().Waiting) == 2 })
			if len(l.booted) != 0 {
				t.Fatal("a VM was started while the slot was in use")
			}
			held.Release()
			if m := waitBoot(t, l); m.spec.Image != tc.want {
				t.Errorf("the VM of the %s pool came first, want the %s", m.spec.Image, tc.want)
			}
			want := ""
			if tc.head > 0 {
				want = tc.head.String()
			}
			if got := second.Snapshot().HeadStart; got != want {
				t.Errorf("status says a head start of %q, want %q", got, want)
			}
		})
	}
}
