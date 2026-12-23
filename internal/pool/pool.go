// Package pool serves one scale set: it listens for jobs, keeps the right
// number of throwaway VMs running for them, and tears each VM down after its
// one job.
package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/bettalab-me/tasuki/internal/config"
	"github.com/bettalab-me/tasuki/internal/guest"
	"github.com/bettalab-me/tasuki/internal/machine"
	"github.com/bettalab-me/tasuki/internal/names"
	"github.com/bettalab-me/tasuki/internal/scheduler"
)

// API is the part of the scale set client a pool needs.
type API interface {
	GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// Remover removes runner registrations, retrying later when GitHub still
// counts a job as running on them (reconcile.Janitor).
type Remover interface {
	Remove(ctx context.Context, runnerID int64, name string)
}

// Session is a message session (scaleset.MessageSessionClient).
type Session interface {
	listener.Client
	Close(ctx context.Context) error
}

// State is where a runner VM is in its life.
type State string

// Runner states, in order.
const (
	StateWaiting   State = "waiting"   // for a host slot
	StateBooting   State = "booting"   // cloning, booting, waiting for SSH
	StateStarting  State = "starting"  // runner launched, not connected yet
	StateIdle      State = "idle"      // connected, waiting for a job
	StateRetiring  State = "retiring"  // idle, being deregistered before it is stopped
	StateBusy      State = "busy"      // running a job
	StateFinishing State = "finishing" // job done, runner exiting
	StateStopping  State = "stopping"  // VM being deleted
)

// Why a runner's VM was stopped early.
var (
	errScaleDown    = errors.New("no longer needed")
	errShutdown     = errors.New("tasuki is shutting down")
	errStartTimeout = errors.New("runner did not connect in time")
	errIdleTimeout  = errors.New("no job arrived within idle_timeout")
	errJobTimeout   = errors.New("job ran longer than max_job_duration")
	errExitTimeout  = errors.New("runner did not exit after its job")
)

// jobGrace is added to max_job_duration before a VM is stopped, so GitHub's
// own job timeout fires first and reports a clean failure.
const jobGrace = 15 * time.Minute

// Options configures a Pool.
type Options struct {
	Pool       config.Pool
	Host       config.Host
	ScaleSetID int
	API        API
	Remover    Remover
	NewSession func(ctx context.Context) (Session, error)
	Scheduler  *scheduler.Scheduler
	Launcher   machine.Launcher
	Log        *slog.Logger

	// Backoff after failed VM starts: Base, doubling up to Max.
	BackoffBase, BackoffMax time.Duration
	// Reconnect delay after the listener fails: Base, doubling up to Max.
	ReconnectBase, ReconnectMax time.Duration
	// ExitTimeout is how long a runner may take to exit after its job.
	ExitTimeout time.Duration
	// IdleGrace is how long a connected runner must have been idle before
	// it is stopped as surplus. A runner prints "Running job" within a
	// second of getting one, while GitHub's JobStarted message can lag by
	// half a minute; the grace keeps a runner that just got a job safe.
	IdleGrace time.Duration
	// SurplusGrace is how long there must have been more runners than jobs
	// before a runner is stopped for it. GitHub takes back a job that no
	// runner picked up within 5 minutes and assigns it again, as a new job,
	// about a second later. Without the grace, a job that waits for a slot
	// would lose its place in the scheduler's queue every 5 minutes.
	SurplusGrace time.Duration
}

// Pool is safe for concurrent use.
type Pool struct {
	name string  // o.Pool.Name, which never changes; readable without mu
	o    Options // o.Pool changes with Update: read it with mu held
	log  *slog.Logger

	mu           sync.Mutex
	runners      map[string]*runner
	stats        *scaleset.RunnerScaleSetStatistic
	session      Session
	lis          *listener.Listener
	failures     int
	backoffUntil time.Time
	retry        *time.Timer
	surplus      []time.Time // since when there is a 1st, 2nd, ... surplus runner
	recheck      *time.Timer // evaluates again when the next one is due
	draining     bool
	stopped      bool
	lastErr      string
	lastErrAt    time.Time

	wg sync.WaitGroup
}

type runner struct {
	name     string
	state    State
	since    time.Time
	created  time.Time
	slot     int
	runnerID int64
	job      string
	repo     string
	listened bool
	hadJob   bool // the runner picked up a job
	jobDone  bool // GitHub reported the job completed
	cancel   context.CancelCauseFunc
	timer    *time.Timer
	timerGen int
}

// New returns a pool. Call Run to start listening.
func New(o Options) *Pool {
	if o.BackoffBase == 0 {
		o.BackoffBase = 30 * time.Second
	}
	if o.BackoffMax == 0 {
		o.BackoffMax = 10 * time.Minute
	}
	if o.ReconnectBase == 0 {
		o.ReconnectBase = 5 * time.Second
	}
	if o.ReconnectMax == 0 {
		o.ReconnectMax = 5 * time.Minute
	}
	if o.ExitTimeout == 0 {
		o.ExitTimeout = 2 * time.Minute
	}
	if o.IdleGrace == 0 {
		o.IdleGrace = time.Minute
	}
	if o.SurplusGrace == 0 {
		o.SurplusGrace = 5 * time.Second
	}
	return &Pool{
		name:    o.Pool.Name,
		o:       o,
		log:     o.Log.With("pool", o.Pool.Name),
		runners: map[string]*runner{},
	}
}

// Name is the pool (and scale set) name.
func (p *Pool) Name() string { return p.name }

// Run listens for jobs until ctx ends, reconnecting after errors. Runner VMs
// keep going when Run returns; call Shutdown to stop them.
func (p *Pool) Run(ctx context.Context) {
	delay := p.o.ReconnectBase
	for ctx.Err() == nil {
		started := time.Now()
		err := p.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		p.noteError(err)
		if time.Since(started) > 5*time.Minute {
			delay = p.o.ReconnectBase
		}
		p.log.Error("listener stopped; reconnecting", "error", err, "retry_in", delay.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, p.o.ReconnectMax)
	}
}

func (p *Pool) listenOnce(ctx context.Context) error {
	sess, err := p.o.NewSession(ctx)
	if err != nil {
		return fmt.Errorf("create message session: %w", err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sess.Close(cctx); err != nil {
			p.log.Warn("could not close message session", "error", err)
		}
	}()
	l, err := listener.New(sess, listener.Config{
		ScaleSetID: p.o.ScaleSetID,
		MaxRunners: p.capacity(),
		Logger:     quietUnlessDebug(ctx, p.log).WithGroup("listener"),
	})
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.session, p.lis = sess, l
	l.SetMaxRunners(p.capacityLocked()) // drain/resume may have changed since New
	p.mu.Unlock()
	p.log.Info("listening for jobs", "scale_set_id", p.o.ScaleSetID, "runs_on", p.name)

	err = l.Run(ctx, p)

	p.mu.Lock()
	p.session, p.lis = nil, nil
	p.mu.Unlock()
	return err
}

func (p *Pool) capacity() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.capacityLocked()
}

func (p *Pool) capacityLocked() int {
	if p.draining {
		return 0
	}
	return p.o.Pool.MaxRunners
}

// Scale implements listener.Scaler. It is never called concurrently.
func (p *Pool) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg == nil {
		p.mu.Lock()
		p.evaluateLocked()
		p.mu.Unlock()
		return nil
	}
	if len(msg.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, j := range msg.JobAvailableMessages {
			p.log.Info("job available", "repo", repoName(j.JobMessageBase), "job", j.JobDisplayName,
				"workflow", j.JobWorkflowRef, "request_id", j.RunnerRequestID)
			ids = append(ids, j.RunnerRequestID)
		}
		p.mu.Lock()
		sess := p.session
		p.mu.Unlock()
		if sess == nil {
			return errors.New("no message session")
		}
		if _, err := sess.AcquireJobs(ctx, ids); err != nil {
			return fmt.Errorf("acquire jobs: %w", err)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, j := range msg.JobStartedMessages {
		p.log.Info("job started", "runner", j.RunnerName, "repo", repoName(j.JobMessageBase),
			"job", j.JobDisplayName, "job_id", j.JobID)
		if r := p.runners[j.RunnerName]; r != nil {
			p.markBusyLocked(r, j.JobDisplayName, repoName(j.JobMessageBase))
		}
	}
	for _, j := range msg.JobCompletedMessages {
		p.log.Info("job completed", "runner", j.RunnerName, "repo", repoName(j.JobMessageBase),
			"job", j.JobDisplayName, "job_id", j.JobID, "result", j.Result)
		if r := p.runners[j.RunnerName]; r != nil && r.state != StateStopping {
			r.jobDone = true
			p.setStateLocked(r, StateFinishing)
			p.armLocked(r, p.o.ExitTimeout, func() { r.cancel(errExitTimeout) })
		}
	}
	if msg.Statistics != nil {
		p.stats = msg.Statistics
	}
	p.evaluateLocked()
	return nil
}

func repoName(j scaleset.JobMessageBase) string {
	if j.OwnerName == "" {
		return j.RepositoryName
	}
	return j.OwnerName + "/" + j.RepositoryName
}

// evaluateLocked starts or cancels runners so that the number of runners
// matches min(max_runners, min_idle + jobs assigned to this scale set), or
// zero while draining or while the pool has no image yet. It starts them at
// once, but stops them only after SurplusGrace, unless the pool is to have none.
func (p *Pool) evaluateLocked() {
	if p.stopped {
		return
	}
	assigned := 0
	if p.stats != nil {
		assigned = p.stats.TotalAssignedJobs
	}
	desired := min(p.o.Pool.MaxRunners, p.o.Pool.MinIdle+assigned)
	if p.draining || p.o.Pool.Image == "" {
		desired = 0
	}

	var active []*runner
	for _, r := range p.runners {
		switch r.state {
		case StateWaiting, StateBooting, StateStarting, StateIdle, StateBusy:
			active = append(active, r)
		}
	}

	grace := p.o.SurplusGrace
	if p.draining || p.o.Pool.Image == "" {
		grace = 0
	}
	due := p.surplusDueLocked(max(0, len(active)-desired), grace)

	switch {
	case desired > len(active):
		if wait := time.Until(p.backoffUntil); wait > 0 {
			if p.retry == nil {
				p.retry = time.AfterFunc(wait, func() {
					p.mu.Lock()
					p.retry = nil
					p.evaluateLocked()
					p.mu.Unlock()
				})
			}
			return
		}
		for range desired - len(active) {
			p.spawnLocked()
		}
	case due > 0:
		// Stop surplus runners that cannot have a job: waiting and booting
		// ones, then connected ones that have been idle for IdleGrace.
		// Runners that are starting, busy or just became idle are left
		// alone; the next evaluation looks at them again.
		sort.Slice(active, func(i, j int) bool { return active[i].created.After(active[j].created) })
		idleFor := func(r *runner) bool { return time.Since(r.since) >= p.o.IdleGrace }
		for _, pick := range []func(*runner) bool{
			func(r *runner) bool { return r.state == StateWaiting },
			func(r *runner) bool { return r.state == StateBooting },
			func(r *runner) bool { return r.state == StateIdle && idleFor(r) },
		} {
			for _, r := range active {
				if due > 0 && r.state != StateStopping && pick(r) {
					p.log.Info("stopping surplus runner VM", "vm", r.name, "state", r.state,
						"assigned_jobs", assigned, "draining", p.draining)
					if r.state == StateIdle {
						p.retireLocked(r, errScaleDown)
					} else {
						r.cancel(errScaleDown)
						p.setStateLocked(r, StateStopping)
					}
					due--
				}
			}
		}
	}
}

// surplusDueLocked notes that there are n surplus runners now, and returns how
// many have been there for the grace. If there are others, it has the pool
// evaluated again when the next one is due.
func (p *Pool) surplusDueLocked(n int, grace time.Duration) int {
	now := time.Now()
	if gone := len(p.surplus) - n; gone > 0 {
		// Either the oldest were stopped, or jobs came back. Which ones is
		// not known, so assume the oldest: that stops none too early.
		p.surplus = slices.Delete(p.surplus, 0, gone)
	}
	for len(p.surplus) < n {
		p.surplus = append(p.surplus, now)
	}
	if p.recheck != nil {
		p.recheck.Stop()
		p.recheck = nil
	}
	for i, since := range p.surplus {
		if wait := grace - now.Sub(since); wait > 0 {
			p.recheck = time.AfterFunc(wait, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				p.evaluateLocked()
			})
			return i
		}
	}
	return n
}

func (p *Pool) spawnLocked() {
	now := time.Now()
	ctx, cancel := context.WithCancelCause(context.Background())
	r := &runner{
		name:    names.VMName(p.o.Host.VMNamePrefix, p.name),
		state:   StateWaiting,
		since:   now,
		created: now,
		slot:    -1,
		cancel:  cancel,
	}
	p.runners[r.name] = r
	p.log.Info("runner VM requested", "vm", r.name)
	p.wg.Add(1)
	go p.lifecycle(ctx, r)
}

// lifecycle takes one runner from slot request to VM deletion.
func (p *Pool) lifecycle(ctx context.Context, r *runner) {
	defer p.wg.Done()
	log := p.log.With("vm", r.name)

	p.mu.Lock()
	headStart := p.o.Pool.HeadStart.Duration
	p.mu.Unlock()
	slot, err := p.o.Scheduler.AcquireAhead(ctx, p.name, headStart)
	if err != nil {
		p.finish(r, nil)
		return
	}
	defer slot.Release()

	// Read the settings only now: the image may have changed while this
	// runner waited for its slot.
	p.mu.Lock()
	r.slot = slot.ID
	spec := machine.Spec{
		Name:  r.name,
		Image: p.o.Pool.Image,
		Slot:  slot.ID,
		CPU:   p.o.Pool.CPU,
		MemGB: p.o.Pool.MemoryGB,
		Dirs:  p.o.Pool.Dirs,
	}
	if ctx.Err() == nil && spec.Image != "" {
		p.setStateLocked(r, StateBooting)
	}
	p.mu.Unlock()
	if ctx.Err() != nil || spec.Image == "" {
		p.finish(r, nil)
		return
	}

	m, err := p.o.Launcher.Boot(ctx, spec)
	if err != nil {
		if ctx.Err() != nil {
			p.finish(r, nil)
			return
		}
		p.finish(r, fmt.Errorf("boot VM: %w", err))
		return
	}

	failure := p.runRunner(ctx, r, m, log)

	p.mu.Lock()
	p.setStateLocked(r, StateStopping)
	p.stopTimerLocked(r)
	runnerID := r.runnerID
	p.mu.Unlock()

	tctx, cancel := context.WithTimeout(context.Background(), p.o.Host.TeardownTimeout.Duration)
	defer cancel()
	if err := m.Destroy(tctx); err != nil {
		log.Error("could not delete VM", "error", err)
	} else {
		log.Info("VM deleted")
	}
	if runnerID != 0 && p.o.Remover != nil {
		// The runner deregisters itself after a job; this covers the cases
		// where it never got one or did not exit cleanly.
		rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
		p.o.Remover.Remove(rctx, runnerID, r.name)
		rcancel()
	}
	p.finish(r, failure)
}

// runRunner registers the runner and runs it in the booted VM. It returns a
// failure only for problems that should slow down further VM starts.
func (p *Pool) runRunner(ctx context.Context, r *runner, m machine.Machine, log *slog.Logger) error {
	// Register the runner only now that the VM is ready, so a VM that fails
	// to boot leaves no runner behind on GitHub.
	jit, err := p.o.API.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: r.name}, p.o.ScaleSetID)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("generate JIT runner config: %w", err)
	}
	if jit == nil || jit.Runner == nil || jit.EncodedJITConfig == "" {
		return errors.New("generate JIT runner config: empty response")
	}

	p.mu.Lock()
	r.runnerID = int64(jit.Runner.ID)
	p.setStateLocked(r, StateStarting)
	p.armLocked(r, p.o.Host.RunnerStartTimeout.Duration, func() { r.cancel(errStartTimeout) })
	p.mu.Unlock()

	runErr := m.RunRunner(ctx, jit.EncodedJITConfig, guest.RunnerEvents{
		Line:       func(line string) { log.Info("runner output", "line", line) },
		Listening:  func() { p.onListening(r) },
		JobRunning: func(job string) { p.mu.Lock(); p.markBusyLocked(r, job, ""); p.mu.Unlock() },
	})

	cause := context.Cause(ctx)
	p.mu.Lock()
	listened := r.listened
	p.mu.Unlock()
	switch {
	case errors.Is(cause, errStartTimeout):
		return errStartTimeout
	case cause != nil:
		if !errors.Is(cause, errShutdown) && !errors.Is(cause, errScaleDown) {
			log.Warn("stopping runner VM", "reason", cause)
		}
		return nil
	case !listened:
		return fmt.Errorf("runner exited before connecting: %v", runErr)
	case runErr != nil:
		log.Warn("runner ended with an error", "error", runErr)
	default:
		log.Info("runner exited")
	}
	return nil
}

func (p *Pool) onListening(r *runner) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r.listened = true
	// A runner got all the way to GitHub: this pool works again.
	p.failures, p.backoffUntil = 0, time.Time{}
	if r.state != StateStarting {
		return
	}
	p.setStateLocked(r, StateIdle)
	p.armIdleLocked(r)
}

func (p *Pool) armIdleLocked(r *runner) {
	p.armLocked(r, p.o.Host.IdleTimeout.Duration, func() {
		if r.state != StateIdle {
			return
		}
		if !p.draining && p.o.Pool.MinIdle > 0 && p.countLocked(StateIdle) <= p.o.Pool.MinIdle {
			p.armIdleLocked(r) // a wanted standby runner: keep it
			return
		}
		p.retireLocked(r, errIdleTimeout)
	})
}

// retireLocked stops an idle runner safely. GitHub may be handing it a job
// right now, and the statistics or a JobStarted message would only show that
// later. So, like GitHub's own controller, it first deregisters the runner:
// once that succeeds the runner cannot get a job and its VM can go. If GitHub
// refuses because the runner already has a job, the runner is kept as busy.
func (p *Pool) retireLocked(r *runner, cause error) {
	if r.runnerID == 0 {
		r.cancel(cause)
		p.setStateLocked(r, StateStopping)
		return
	}
	p.setStateLocked(r, StateRetiring)
	p.stopTimerLocked(r)
	id := r.runnerID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := p.o.API.RemoveRunner(ctx, id)
		cancel()
		p.mu.Lock()
		defer p.mu.Unlock()
		if r.state != StateRetiring {
			return // it got a job meanwhile, or is being stopped anyway
		}
		switch {
		case err == nil || isGone(err):
			r.runnerID = 0 // deregistered: nothing left to remove later
			r.cancel(cause)
			p.setStateLocked(r, StateStopping)
		case errors.Is(err, scaleset.JobStillRunningError):
			p.log.Info("runner got a job while being stopped; keeping it", "vm", r.name)
			p.markBusyLocked(r, "", "")
		default:
			p.log.Warn("could not deregister idle runner; keeping it for now", "vm", r.name, "error", err)
			p.setStateLocked(r, StateIdle)
			p.armIdleLocked(r)
		}
	}()
}

func isGone(err error) bool {
	return errors.Is(err, scaleset.NotFoundError) || errors.Is(err, scaleset.RunnerNotFoundError)
}

func (p *Pool) markBusyLocked(r *runner, job, repo string) {
	if job != "" && r.job == "" {
		r.job = job
	}
	if repo != "" {
		r.repo = repo
	}
	switch r.state {
	case StateStarting, StateIdle, StateRetiring:
		r.listened, r.hadJob = true, true
		p.setStateLocked(r, StateBusy)
		p.armLocked(r, p.o.Pool.MaxJobDuration.Duration+jobGrace, func() { r.cancel(errJobTimeout) })
	}
}

func (p *Pool) countLocked(s State) int {
	n := 0
	for _, r := range p.runners {
		if r.state == s {
			n++
		}
	}
	return n
}

// finish forgets the runner, updates the failure backoff and re-evaluates.
func (p *Pool) finish(r *runner, failure error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopTimerLocked(r)
	r.cancel(nil)
	delete(p.runners, r.name)
	if r.hadJob && !r.jobDone && p.stats != nil && p.stats.TotalAssignedJobs > 0 {
		// The runner finished its job before GitHub's JobCompleted message
		// (and fresh statistics) arrived. Don't boot a VM for that job again.
		st := *p.stats
		st.TotalAssignedJobs--
		p.stats = &st
	}
	if failure != nil {
		p.failures++
		wait := min(p.o.BackoffBase<<min(p.failures-1, 16), p.o.BackoffMax)
		p.backoffUntil = time.Now().Add(wait)
		p.lastErr, p.lastErrAt = failure.Error(), time.Now()
		p.log.Error("runner VM failed", "vm", r.name, "error", failure,
			"consecutive_failures", p.failures, "next_try_in", wait.String())
	} else if r.listened {
		p.failures = 0
	}
	p.evaluateLocked()
}

func (p *Pool) setStateLocked(r *runner, s State) {
	if r.state == s {
		return
	}
	p.log.Debug("runner state", "vm", r.name, "from", r.state, "to", s)
	r.state, r.since = s, time.Now()
}

// armLocked replaces the runner's timer. fn runs with p.mu held.
func (p *Pool) armLocked(r *runner, d time.Duration, fn func()) {
	p.stopTimerLocked(r)
	gen := r.timerGen
	r.timer = time.AfterFunc(d, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if r.timerGen == gen {
			fn()
		}
	})
}

func (p *Pool) stopTimerLocked(r *runner) {
	r.timerGen++
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
}

func (p *Pool) noteError(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastErr, p.lastErrAt = err.Error(), time.Now()
}

// Update replaces the pool's settings, all but its name. Runner VMs that
// already booted keep what they started with. An empty image stops new VMs
// from starting until an image is set.
func (p *Pool) Update(pc config.Pool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pc.Name = p.name
	old := p.o.Pool
	p.o.Pool = pc
	if old.Image != pc.Image {
		p.log.Info("pool image changed", "from", old.Image, "to", pc.Image)
		// A new image deserves a fresh start.
		p.failures, p.backoffUntil = 0, time.Time{}
	}
	if p.lis != nil {
		p.lis.SetMaxRunners(p.capacityLocked())
	}
	p.evaluateLocked()
}

// SetDraining stops (or resumes) starting new VMs. Running jobs finish.
func (p *Pool) SetDraining(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.draining == on {
		return
	}
	p.draining = on
	if p.lis != nil {
		p.lis.SetMaxRunners(p.capacityLocked())
	}
	p.log.Info("draining changed", "draining", on)
	p.evaluateLocked()
}

// Shutdown stops every runner VM and waits until they are deleted or ctx
// ends. Jobs still running on them fail.
func (p *Pool) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	p.stopped = true
	if p.retry != nil {
		p.retry.Stop()
	}
	if p.recheck != nil {
		p.recheck.Stop()
	}
	for _, r := range p.runners {
		r.cancel(errShutdown)
	}
	p.mu.Unlock()

	done := make(chan struct{})
	go func() { p.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Status is a snapshot for `tasuki status`.
type Status struct {
	Name         string                            `json:"name"`
	Image        string                            `json:"image"`
	ScaleSetID   int                               `json:"scale_set_id"`
	MaxRunners   int                               `json:"max_runners"`
	HeadStart    string                            `json:"head_start,omitempty"`
	Listening    bool                              `json:"listening"`
	Draining     bool                              `json:"draining"`
	Failures     int                               `json:"consecutive_failures"`
	BackoffUntil *time.Time                        `json:"backoff_until,omitempty"`
	LastError    string                            `json:"last_error,omitempty"`
	LastErrorAt  *time.Time                        `json:"last_error_at,omitempty"`
	Statistics   *scaleset.RunnerScaleSetStatistic `json:"statistics,omitempty"`
	Runners      []RunnerStatus                    `json:"runners"`
}

// RunnerStatus is one runner VM.
type RunnerStatus struct {
	Name    string    `json:"name"`
	State   State     `json:"state"`
	Since   time.Time `json:"since"`
	Created time.Time `json:"created"`
	Slot    *int      `json:"slot,omitempty"`
	Job     string    `json:"job,omitempty"`
	Repo    string    `json:"repo,omitempty"`
}

// Snapshot returns the current state.
func (p *Pool) Snapshot() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := Status{
		Name: p.o.Pool.Name, Image: p.o.Pool.Image, ScaleSetID: p.o.ScaleSetID,
		MaxRunners: p.o.Pool.MaxRunners, Listening: p.lis != nil, Draining: p.draining,
		Failures: p.failures, LastError: p.lastErr, Runners: []RunnerStatus{},
	}
	if d := p.o.Pool.HeadStart.Duration; d > 0 {
		st.HeadStart = d.String()
	}
	if t := p.backoffUntil; time.Now().Before(t) {
		st.BackoffUntil = &t
	}
	if !p.lastErrAt.IsZero() {
		t := p.lastErrAt
		st.LastErrorAt = &t
	}
	if p.stats != nil {
		s := *p.stats
		st.Statistics = &s
	}
	for _, r := range p.runners {
		rs := RunnerStatus{Name: r.name, State: r.state, Since: r.since, Created: r.created, Job: r.job, Repo: r.repo}
		if r.slot >= 0 {
			slot := r.slot
			rs.Slot = &slot
		}
		st.Runners = append(st.Runners, rs)
	}
	sort.Slice(st.Runners, func(i, j int) bool { return st.Runners[i].Created.Before(st.Runners[j].Created) })
	return st
}

// Has reports whether name is one of this pool's runner VMs.
func (p *Pool) Has(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.runners[name]
	return ok
}

// ActiveVMs counts runners that hold or wait for a VM.
func (p *Pool) ActiveVMs() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.runners)
}
