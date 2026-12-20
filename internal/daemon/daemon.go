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
	pools   []*pool.Pool

	mu       sync.Mutex
	draining bool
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

	client, err := ghapi.NewClient(cfg.GitHub, version, log)
	if err != nil {
		return err
	}
	// The network may not be up yet right after boot: keep trying.
	var sets []*scaleset.RunnerScaleSet
	err = retry(ctx, log, "register scale sets", func() error {
		groupID, err := ghapi.RunnerGroupID(ctx, client, cfg.GitHub.RunnerGroup)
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
		// VMs, which already hold slots. That includes leftovers cleanup
		// could not stop.
		n := 0
	vms:
		for _, v := range vms {
			if !v.Running {
				continue
			}
			for _, p := range d.pools {
				if p.Has(v.Name) {
					continue vms
				}
			}
			n++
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
	sctx, cancel := context.WithTimeout(context.Background(), ShutdownTimeout)
	defer cancel()
	var swg sync.WaitGroup
	for _, p := range d.pools {
		swg.Add(1)
		go func() {
			defer swg.Done()
			if err := p.Shutdown(sctx); err != nil {
				log.Error("pool did not shut down cleanly", "pool", p.Name(), "error", err)
			}
		}()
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
}

func (d *daemon) Status() control.Status {
	d.mu.Lock()
	draining := d.draining
	d.mu.Unlock()
	st := control.Status{
		Version:     d.version,
		PID:         os.Getpid(),
		StartedAt:   d.started,
		Draining:    draining,
		MinFreeGB:   d.cfg.Host.MinFreeDiskGB,
		Scheduler:   d.sched.Snapshot(),
		GeneratedAt: time.Now(),
	}
	if free, err := vm.FreeBytes(); err == nil {
		st.DiskFreeGB = int(free >> 30)
	}
	st.RunningVMs = len(st.Scheduler.Held)
	for _, p := range d.pools {
		st.Pools = append(st.Pools, p.Snapshot())
	}
	return st
}
