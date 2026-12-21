// Package machine boots one throwaway VM for one job and tears it down.
package machine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/bettalab-me/tasuki/internal/config"
	"github.com/bettalab-me/tasuki/internal/guest"
	"github.com/bettalab-me/tasuki/internal/keychain"
	"github.com/bettalab-me/tasuki/internal/names"
	"github.com/bettalab-me/tasuki/internal/vm"
)

// ErrLowDisk is returned when the Tart volume is below host.min_free_disk_gb.
var ErrLowDisk = errors.New("not enough free disk space")

// Spec describes the VM to boot.
type Spec struct {
	Name  string // VM name, also the runner name
	Image string
	Slot  int // host slot; selects the MAC address
	CPU   int
	MemGB int
	Dirs  []config.Dir
	// KeepHostname skips renaming the VM (for build VMs, whose name would
	// otherwise end up in the image).
	KeepHostname bool
}

// Machine is a booted VM that answers over SSH.
type Machine interface {
	Name() string
	// RunRunner starts the runner and blocks until it exits.
	RunRunner(ctx context.Context, jitConfig string, ev guest.RunnerEvents) error
	// Exec runs a shell command in the VM as the SSH user, with stdin (may
	// be nil), and sends its output to out.
	Exec(ctx context.Context, cmd string, stdin io.Reader, out io.Writer) error
	// PowerOff shuts the VM down cleanly and waits until it has stopped.
	// The VM is kept (used when building an image).
	PowerOff(ctx context.Context) error
	// Destroy stops and deletes the VM. Safe to call more than once.
	Destroy(ctx context.Context) error
}

// Launcher boots machines.
type Launcher interface {
	Boot(ctx context.Context, spec Spec) (Machine, error)
}

// Tart boots machines with Tart and reaches them over SSH.
type Tart struct {
	Driver *vm.Tart
	Dialer *guest.Dialer
	Host   config.Host
	Log    *slog.Logger
}

// Boot clones the image, boots it and waits until SSH logins work. On
// failure the partly created VM is removed again.
func (t *Tart) Boot(ctx context.Context, spec Spec) (Machine, error) {
	h := t.Host
	log := t.Log.With("vm", spec.Name)

	if h.KeychainPasswordPath != "" {
		if err := keychain.Unlock(ctx, h.KeychainPath, h.KeychainPasswordPath); err != nil {
			log.Warn("could not unlock the login keychain; VMs may fail to start", "error", err)
		}
	}
	if free, err := vm.FreeBytes(); err != nil {
		log.Warn("could not check free disk space", "error", err)
	} else if min := uint64(h.MinFreeDiskGB) << 30; free < min {
		return nil, fmt.Errorf("%w: %d GB free, need %d GB", ErrLowDisk, free>>30, h.MinFreeDiskGB)
	}

	begin := time.Now()
	// Never touch a VM this call did not create: refuse a name that is taken
	// (random names make this practically impossible, but cleanup below
	// would otherwise delete somebody else's VM).
	if ok, err := t.Driver.Exists(ctx, spec.Name); err != nil {
		return nil, err
	} else if ok {
		return nil, fmt.Errorf("a VM named %s already exists", spec.Name)
	}
	cctx, cancel := context.WithTimeout(ctx, h.CloneTimeout.Duration)
	err := t.Driver.Clone(cctx, spec.Image, spec.Name)
	cancel()
	if err != nil {
		// The clone may exist partly; remove it if it does.
		t.deleteIfExists(spec.Name, log)
		return nil, err
	}
	m := &tartMachine{t: t, name: spec.Name, log: log}
	fail := func(err error) (Machine, error) {
		dctx, cancel := context.WithTimeout(context.Background(), h.TeardownTimeout.Duration)
		defer cancel()
		if derr := m.Destroy(dctx); derr != nil {
			log.Error("could not remove VM after failed boot", "error", derr)
		}
		return nil, err
	}

	mem := spec.MemGB * 1024
	if err := t.Driver.Set(ctx, spec.Name, vm.Settings{CPU: spec.CPU, MemoryMB: mem, MAC: names.SlotMAC(spec.Slot)}); err != nil {
		return fail(err)
	}
	dirs := make([]vm.Dir, len(spec.Dirs))
	for i, d := range spec.Dirs {
		dirs[i] = vm.Dir{Name: d.Name, HostPath: d.HostPath, ReadOnly: d.IsReadOnly()}
	}
	proc, err := t.Driver.Start(spec.Name, dirs)
	if err != nil {
		return fail(err)
	}
	m.proc = proc

	bctx, cancel := context.WithTimeout(ctx, h.BootTimeout.Duration)
	defer cancel()
	conn, ip, err := t.waitSSH(bctx, spec.Name, names.SlotMAC(spec.Slot), proc)
	if err != nil {
		return fail(err)
	}
	m.conn = conn
	log.Info("VM is up", "ip", ip, "slot", spec.Slot, "took", time.Since(begin).Round(100*time.Millisecond).String())

	if h.ShouldSetHostname() && !spec.KeepHostname {
		if err := conn.SetHostname(ctx, spec.Name); err != nil {
			log.Warn("could not set the VM's hostname", "error", err)
		}
	}
	return m, nil
}

// waitSSH waits until the VM accepts an SSH login. `tart ip` may answer
// at once with the previous lease of this slot's MAC address, so the address
// is looked up again now and then in case the VM got a different one. A
// login only counts if the machine behind the address has this slot's MAC
// address, so tasuki never runs a job on some other VM that happens to
// accept its key.
func (t *Tart) waitSSH(ctx context.Context, name, mac string, proc *vm.Process) (*guest.Conn, string, error) {
	ip, err := t.Driver.IP(ctx, name, t.Host.BootTimeout.Duration)
	if err != nil {
		return nil, "", vmExited(proc, err)
	}
	lastLookup := time.Now()
	var lastErr error
	for {
		conn, err := t.Dialer.Dial(ctx, ip, 3*time.Second)
		if err == nil {
			out, err := conn.Output(ctx, "/sbin/ifconfig -a")
			if err == nil && strings.Contains(strings.ToLower(out), "ether "+mac) {
				return conn, ip, nil
			}
			conn.Close()
			err = fmt.Errorf("the machine at %s is not this VM (MAC %s not found)", ip, mac)
			lastLookup = time.Time{} // look the address up again now
		}
		lastErr = err
		select {
		case <-proc.Done():
			return nil, "", vmExited(proc, errors.New("VM stopped while booting"))
		case <-ctx.Done():
			return nil, "", fmt.Errorf("VM did not accept SSH logins at %s in time: %w", ip, lastErr)
		case <-time.After(time.Second):
		}
		if time.Since(lastLookup) > 5*time.Second {
			lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if newIP, err := t.Driver.IP(lctx, name, 0); err == nil && newIP != ip {
				t.Log.Debug("VM address changed", "vm", name, "from", ip, "to", newIP)
				ip = newIP
			}
			cancel()
			lastLookup = time.Now()
		}
	}
}

func vmExited(proc *vm.Process, err error) error {
	select {
	case <-proc.Done():
		return fmt.Errorf("%w (tart run exited: %v; output: %s)", err, proc.Err(), proc.Output())
	default:
		return err
	}
}

func (t *Tart) deleteIfExists(name string, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), t.Host.TeardownTimeout.Duration)
	defer cancel()
	if ok, err := t.Driver.Exists(ctx, name); err == nil && ok {
		if err := t.Driver.Delete(ctx, name); err != nil {
			log.Error("could not delete partial clone", "error", err)
		}
	}
}

type tartMachine struct {
	t    *Tart
	name string
	log  *slog.Logger
	proc *vm.Process
	conn *guest.Conn

	destroyed bool
}

func (m *tartMachine) Name() string { return m.name }

func (m *tartMachine) RunRunner(ctx context.Context, jit string, ev guest.RunnerEvents) error {
	// Stop waiting as soon as the VM itself goes away.
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-m.proc.Done():
			cancel()
		case <-rctx.Done():
		}
	}()
	err := m.conn.RunRunner(rctx, m.t.Host.RunnerDir, jit, ev)
	if ctx.Err() == nil && rctx.Err() != nil {
		return vmExited(m.proc, errors.New("VM stopped while the runner was running"))
	}
	return err
}

func (m *tartMachine) Exec(ctx context.Context, cmd string, stdin io.Reader, out io.Writer) error {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-m.proc.Done():
			cancel()
		case <-rctx.Done():
		}
	}()
	err := m.conn.Run(rctx, cmd, stdin, out)
	if ctx.Err() == nil && rctx.Err() != nil {
		return vmExited(m.proc, errors.New("VM stopped while running a command"))
	}
	return err
}

// PowerOff asks macOS to shut down and waits for the VM to stop, so that
// everything written in the guest is on disk. If the guest does not stop
// in time, Tart stops it.
func (m *tartMachine) PowerOff(ctx context.Context) error {
	// Shut down in the background so the SSH session returns at once.
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	out, err := m.conn.Output(sctx, `sudo -n true && { (sleep 1; sudo -n /sbin/shutdown -h now) </dev/null >/dev/null 2>&1 & }`)
	cancel()
	if err != nil {
		m.log.Warn("could not shut the guest down; stopping the VM", "error", err, "output", out)
	}
	m.conn.Close()
	wait := 3 * time.Minute
	if err != nil {
		wait = 0
	}
	select {
	case <-m.proc.Done():
		return nil
	case <-time.After(wait):
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := m.t.Driver.Stop(ctx, m.name, time.Minute); err != nil {
		return fmt.Errorf("stop VM %s: %w", m.name, err)
	}
	select {
	case <-m.proc.Done():
		return nil
	case <-time.After(30 * time.Second):
		return fmt.Errorf("VM %s did not stop", m.name)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Destroy stops the VM (it is thrown away, so there is no graceful shutdown
// to wait for) and deletes it.
func (m *tartMachine) Destroy(ctx context.Context) error {
	if m.destroyed {
		return nil
	}
	if m.conn != nil {
		m.conn.Close()
	}
	if m.proc != nil {
		select {
		case <-m.proc.Done():
		default:
			if err := m.t.Driver.Stop(ctx, m.name, 2*time.Second); err != nil {
				m.log.Warn("tart stop failed; killing tart run", "error", err)
				m.proc.Kill()
			}
			select {
			case <-m.proc.Done():
			case <-time.After(30 * time.Second):
				m.proc.Kill()
				select {
				case <-m.proc.Done():
				case <-time.After(15 * time.Second):
					m.log.Error("tart run did not exit after SIGKILL")
				}
			}
		}
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = m.t.Driver.Delete(ctx, m.name); err == nil {
			break
		}
		if ok, eerr := m.t.Driver.Exists(ctx, m.name); eerr == nil && !ok {
			err = nil
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("delete VM %s: %w", m.name, err)
		case <-time.After(2 * time.Second):
		}
	}
	if err != nil {
		return fmt.Errorf("delete VM %s: %w", m.name, err)
	}
	m.destroyed = true
	return nil
}
