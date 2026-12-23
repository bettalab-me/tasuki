// Package daemon wires everything together for `tasuki run`.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/actions/scaleset"

	"github.com/bettalab-me/tasuki/internal/builder"
	"github.com/bettalab-me/tasuki/internal/config"
	"github.com/bettalab-me/tasuki/internal/control"
	"github.com/bettalab-me/tasuki/internal/ghapi"
	"github.com/bettalab-me/tasuki/internal/guest"
	"github.com/bettalab-me/tasuki/internal/keychain"
	"github.com/bettalab-me/tasuki/internal/machine"
	"github.com/bettalab-me/tasuki/internal/pool"
	"github.com/bettalab-me/tasuki/internal/reconcile"
	"github.com/bettalab-me/tasuki/internal/scheduler"
	"github.com/bettalab-me/tasuki/internal/vm"
)

// ShutdownTimeout bounds how long stopping all VMs may take on exit.
const ShutdownTimeout = 90 * time.Second

// Lock takes the instance lock in stateDir, so only one tasuki (or one
// `tasuki cleanup`) manages the VMs at a time. Close the file to unlock.
func Lock(stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "tasuki.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another tasuki process is running (instance lock is held)")
		}
		return nil, err
	}
	return f, nil
}

type daemon struct {
	cfg     *config.Config
	version string
	log     *slog.Logger
	started time.Time
	sched   *scheduler.Scheduler
	pools   []*pool.Pool   // from the config file
	recipes *recipeManager // nil without [recipes]

	mu       sync.Mutex
	draining bool
	holds    []*control.Hold // slots kept for VMs tasuki does not run
}

// Run serves all pools until ctx ends, then deletes every runner VM.
func Run(ctx context.Context, cfg *config.Config, version string, log *slog.Logger) error {
	h := cfg.Host
	lock, err := Lock(h.StateDir)
	if err != nil {
		return err
	}
	defer lock.Close()

	tartPath, err := vm.FindTart(h.TartPath)
	if err != nil {
		return err
	}
	driver := vm.NewTart(tartPath)
	tv, err := driver.Version(ctx)
	if err != nil {
		return err
	}
	log.Info("starting tasuki", "version", version, "config", cfg.Path, "tart", tartPath,
		"tart_version", tv, "max_macos_vms", h.MaxMacOSVMs, "pools", len(cfg.Pools))

	if h.KeychainPasswordPath != "" {
		if err := keychain.Unlock(ctx, h.KeychainPath, h.KeychainPasswordPath); err != nil {
			return err
		}
		log.Info("login keychain unlocked", "keychain", h.KeychainPath)
	}
	if err := ghapi.CheckKeyFile(h.SSHPrivateKeyPath); err != nil {
		return err
	}
	dialer, err := guest.NewDialer(h.SSHPrivateKeyPath, h.SSHUser)
	if err != nil {
		return err
	}
	if err := checkImages(ctx, driver, cfg.Pools); err != nil {
		return err
	}

	if r := cfg.Recipes; r != nil && r.GitSSHKeyPath != "" {
		if err := ghapi.CheckKeyFile(r.GitSSHKeyPath); err != nil {
			return fmt.Errorf("recipes.git_ssh_key_path: %w", err)
		}
	}

	client, err := ghapi.NewClient(cfg.GitHub, version, log)
	if err != nil {
		return err
	}
	// The network may not be up yet right after boot: keep trying.
	var sets []*scaleset.RunnerScaleSet
	var groupID int
	err = retry(ctx, log, "register scale sets", func() error {
		var err error
		groupID, err = ghapi.RunnerGroupID(ctx, client, cfg.GitHub.RunnerGroup)
		if err != nil {
			return err
		}
		sets = sets[:0]
		for _, p := range cfg.Pools {
			set, err := ghapi.EnsureScaleSet(ctx, client, groupID, p, log)
			if err != nil {
				return err
			}
			sets = append(sets, set)
		}
		return nil
	})
	if err != nil {
		return err
	}

	janitor := reconcile.NewJanitor(client, log)
	removed, err := reconcile.Cleanup(ctx, driver, client, janitor, h.VMNamePrefix, log)
	if err != nil {
		log.Error("cleanup of leftover VMs was incomplete", "error", err)
	}
	if len(removed) > 0 {
		log.Info("cleaned up after the previous run", "vms", removed)
	}

	d := &daemon{cfg: cfg, version: version, log: log, started: time.Now()}
	d.sched = scheduler.New(h.MaxMacOSVMs, func(ctx context.Context) (int, error) {
		vms, err := driver.List(ctx)
		if err != nil {
			return 0, err
		}
		// Every running VM takes capacity except this process's own runner
		// and build VMs, which already hold slots. That includes leftovers
		// cleanup could not stop.
		n := 0
		for _, v := range vms {
			if v.Running && !d.owns(v.Name) {
				n++
			}
		}
		return n, nil
	}, log.With("component", "scheduler"))

	launcher := &machine.Tart{Driver: driver, Dialer: dialer, Host: h, Log: log}
	host, _ := os.Hostname()
	for i, pc := range cfg.Pools {
		set := sets[i]
		d.pools = append(d.pools, pool.New(pool.Options{
			Pool:       pc,
			Host:       h,
			ScaleSetID: set.ID,
			API:        client,
			Remover:    janitor,
			NewSession: func(ctx context.Context) (pool.Session, error) {
				return client.MessageSessionClient(ctx, set.ID, host)
			},
			Scheduler: d.sched,
			Launcher:  launcher,
			Log:       log,
		}))
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	recipesDone := make(chan struct{})
	if rc := cfg.Recipes; rc != nil {
		b := &builder.Builder{
			Driver:        driver,
			Launcher:      launcher,
			Scheduler:     d.sched,
			AuthorizedKey: builder.AuthorizedKey(dialer.PublicKey()),
			SSHUser:       h.SSHUser,
			RunnerDir:     h.RunnerDir,
			LogDir:        rc.LogDir,
			Log:           log.With("component", "builder"),
		}
		deps := recipeDeps{
			sync: gitSource(*rc, h.StateDir),
			ensureSet: func(ctx context.Context, pc config.Pool) (int, error) {
				set, err := ghapi.EnsureScaleSet(ctx, client, groupID, pc, log)
				if err != nil {
					return 0, err
				}
				return set.ID, nil
			},
			startPool: func(pc config.Pool, id int) recipePool {
				p := pool.New(pool.Options{
					Pool:       pc,
					Host:       h,
					ScaleSetID: id,
					API:        client,
					Remover:    janitor,
					NewSession: func(ctx context.Context) (pool.Session, error) {
						return client.MessageSessionClient(ctx, id, host)
					},
					Scheduler: d.sched,
					Launcher:  launcher,
					Log:       log,
				})
				pctx, cancel := context.WithCancel(runCtx)
				done := make(chan struct{})
				// In wg too, so tasuki does not exit before the listener has
				// closed its message session (GitHub refuses a new session
				// for a while otherwise).
				wg.Add(1)
				go func() { defer wg.Done(); defer close(done); p.Run(pctx) }()
				return &runningPool{Pool: p, cancel: cancel, done: done}
			},
			stopPool: func(rp recipePool) {
				p := rp.(*runningPool)
				p.cancel()
				<-p.done
				sctx, cancel := context.WithTimeout(context.Background(), ShutdownTimeout)
				defer cancel()
				if err := p.Shutdown(sctx); err != nil {
					log.Error("recipe pool did not shut down cleanly", "pool", p.Name(), "error", err)
				}
			},
			deleteSet: client.DeleteRunnerScaleSet,
			list:      driver.List,
			stamp:     vm.Stamp,
			imageTime: vm.ModTime,
			deleteVM: func(ctx context.Context, name string) error {
				// A build VM left by a crash may still be running.
				_ = driver.Stop(ctx, name, 2*time.Second)
				return driver.Delete(ctx, name)
			},
			build:    b.Build,
			building: b.Has,
		}
		extra := []string{builder.AuthorizedKey(dialer.PublicKey()), h.SSHUser, h.RunnerDir}
		d.recipes = newRecipeManager(*rc, h, cfg.Pools, extra, deps, log)
		go func() { defer close(recipesDone); d.recipes.Run(ctx) }()
	} else {
		close(recipesDone)
	}
	wg.Add(1)
	go func() { defer wg.Done(); d.sched.Run(runCtx, 15*time.Second) }()
	wg.Add(1)
	go func() { defer wg.Done(); janitor.Run(runCtx, 2*time.Minute) }()
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := control.Serve(runCtx, h.StateDir, d); err != nil {
			log.Error("control socket stopped", "error", err)
		}
	}()
	for _, p := range d.pools {
		wg.Add(1)
		go func() { defer wg.Done(); p.Run(runCtx) }()
	}

	<-ctx.Done()
	log.Info("shutting down: stopping runner VMs")
	if d.recipes != nil {
		d.recipes.SetDraining(true) // no new VMs or builds from recipe pools meanwhile
	}
	sctx, cancel := context.WithTimeout(context.Background(), ShutdownTimeout)
	defer cancel()
	var swg sync.WaitGroup
	shutdown := func(p *pool.Pool) {
		swg.Add(1)
		go func() {
			defer swg.Done()
			if err := p.Shutdown(sctx); err != nil {
				log.Error("pool did not shut down cleanly", "pool", p.Name(), "error", err)
			}
		}()
	}
	for _, p := range d.pools {
		shutdown(p)
	}
	// The recipe manager stops adding pools and cleans up a running build
	// first; then its pools are shut down too.
	select {
	case <-recipesDone:
	case <-sctx.Done():
	}
	if d.recipes != nil {
		for _, rp := range d.recipes.Pools() {
			shutdown(rp.(*runningPool).Pool)
		}
	}
	swg.Wait()
	stop()
	wg.Wait()
	log.Info("stopped")
	return nil
}

// checkImages makes sure every pool's image exists locally (as a local VM or
// in the OCI cache). A missing OCI image would be pulled on first use, which
// can take long; a missing local image is a configuration error.
func checkImages(ctx context.Context, d *vm.Tart, pools []config.Pool) error {
	vms, err := d.List(ctx)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, v := range vms {
		have[v.Name] = true
	}
	var errs []error
	for _, p := range pools {
		if !have[p.Image] {
			errs = append(errs, fmt.Errorf("pool %q: image %q not found in `tart list`", p.Name, p.Image))
		}
	}
	return errors.Join(errs...)
}

// runningPool is a recipe pool with its listener goroutine.
type runningPool struct {
	*pool.Pool
	cancel context.CancelFunc
	done   chan struct{}
}

// owns reports whether vmName is a runner or build VM of this process.
func (d *daemon) owns(vmName string) bool {
	for _, p := range d.pools {
		if p.Has(vmName) {
			return true
		}
	}
	return d.recipes != nil && d.recipes.Has(vmName)
}

func retry(ctx context.Context, log *slog.Logger, what string, fn func() error) error {
	delay := 5 * time.Second
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, scaleset.UnauthorizedError) || errors.Is(err, scaleset.BadRequestError) {
			return fmt.Errorf("%s: %w", what, err)
		}
		log.Error("failed; retrying", "what", what, "error", err, "retry_in", delay.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, time.Minute)
	}
}

func (d *daemon) SetDraining(on bool) {
	d.mu.Lock()
	d.draining = on
	d.mu.Unlock()
	for _, p := range d.pools {
		p.SetDraining(on)
	}
	if d.recipes != nil {
		d.recipes.SetDraining(on)
	}
}

// Hold implements control.Daemon. A hold is not affected by draining: it
// starts no VM of tasuki's.
func (d *daemon) Hold(ctx context.Context, name string) (int, func(), error) {
	sl, err := d.sched.AcquireFirst(ctx, "hold:"+name)
	if err != nil {
		return 0, nil, err
	}
	h := &control.Hold{Name: name, Slot: sl.ID, Since: time.Now()}
	d.mu.Lock()
	d.holds = append(d.holds, h)
	d.mu.Unlock()
	d.log.Info("slot held for a VM outside tasuki", "hold", name, "slot", sl.ID)
	var once sync.Once
	return sl.ID, func() {
		once.Do(func() {
			d.mu.Lock()
			for i, x := range d.holds {
				if x == h {
					d.holds = append(d.holds[:i], d.holds[i+1:]...)
					break
				}
			}
			sl.Release() // under d.mu, so Status sees both changes at once
			d.mu.Unlock()
			d.log.Info("held slot released", "hold", name, "slot", sl.ID,
				"held_for", time.Since(h.Since).Round(time.Second).String())
		})
	}, nil
}

func (d *daemon) Status() control.Status {
	d.mu.Lock()
	draining := d.draining
	holds := make([]control.Hold, 0, len(d.holds))
	for _, h := range d.holds {
		holds = append(holds, *h)
	}
	sched := d.sched.Snapshot()
	d.mu.Unlock()
	st := control.Status{
		Version:     d.version,
		PID:         os.Getpid(),
		StartedAt:   d.started,
		Draining:    draining,
		MinFreeGB:   d.cfg.Host.MinFreeDiskGB,
		Scheduler:   sched,
		Holds:       holds,
		GeneratedAt: time.Now(),
	}
	if free, err := vm.FreeBytes(); err == nil {
		st.DiskFreeGB = int(free >> 30)
	}
	st.RunningVMs = max(0, len(st.Scheduler.Held)-len(holds))
	for _, p := range d.pools {
		st.Pools = append(st.Pools, p.Snapshot())
	}
	if d.recipes != nil {
		for _, p := range d.recipes.Pools() {
			st.Pools = append(st.Pools, p.Snapshot())
		}
		st.Recipes = d.recipes.Status()
		st.Builds = d.recipes.Builds()
	}
	return st
}
