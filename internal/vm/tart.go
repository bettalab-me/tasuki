// Package vm drives Tart through its command-line interface.
package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Info is one entry of `tart list`.
type Info struct {
	Name    string `json:"Name"`
	Source  string `json:"Source"` // "local" or "OCI"
	State   string `json:"State"`
	Running bool   `json:"Running"`
}

// Settings are applied with `tart set`. Zero values are left unchanged.
type Settings struct {
	CPU      int
	MemoryMB int
	MAC      string
}

// Dir is a host directory shared into the VM.
type Dir struct {
	Name     string
	HostPath string
	ReadOnly bool
}

// Tart runs the tart binary. The zero value is not usable; use NewTart.
type Tart struct {
	path string
	env  []string
}

// NewTart returns a driver for the tart binary at path.
func NewTart(path string) *Tart {
	// Never let a clone prune the user's OCI cache to make room.
	return &Tart{path: path, env: append(os.Environ(), "TART_NO_AUTO_PRUNE=1")}
}

// Path is the tart binary in use.
func (t *Tart) Path() string { return t.path }

// Where FindTart looks when tart is not in $PATH. A LaunchDaemon's $PATH has
// only the system directories, so Homebrew's and mise's are named here.
var (
	misePaths = []string{"mise", "/usr/local/bin/mise"}
	brewPaths = []string{"/opt/homebrew/bin/tart", "/usr/local/bin/tart"}
)

// FindTart resolves the tart binary: the configured path, then $PATH, then
// `mise which tart` (mise from $PATH or /usr/local/bin/mise), then where
// Homebrew installs it.
func FindTart(configured string) (string, error) {
	if configured != "" {
		if _, err := os.Stat(configured); err != nil {
			return "", fmt.Errorf("host.tart_path: %w", err)
		}
		return configured, nil
	}
	if p, err := exec.LookPath("tart"); err == nil {
		return p, nil
	}
	for _, mise := range misePaths {
		m, err := exec.LookPath(mise)
		if err != nil {
			continue
		}
		cmd := exec.Command(m, "which", "tart")
		cmd.Dir = "/"
		out, err := cmd.Output()
		if p := strings.TrimSpace(string(out)); err == nil && p != "" {
			return p, nil
		}
	}
	for _, brew := range brewPaths {
		if p, err := exec.LookPath(brew); err == nil {
			return p, nil
		}
	}
	return "", errors.New("tart not found: install it (https://tart.run/quick-start/) or set host.tart_path")
}

func (t *Tart) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, t.path, args...)
	cmd.Env = t.env
	cmd.Dir = "/"
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("tart %s: %w", args[0], ctx.Err())
		}
		return "", fmt.Errorf("tart %s: %w: %s", args[0], err, msg)
	}
	return stdout.String(), nil
}

// Version returns `tart --version`.
func (t *Tart) Version(ctx context.Context) (string, error) {
	out, err := t.run(ctx, "--version")
	return strings.TrimSpace(out), err
}

// List returns all VMs of the current user.
func (t *Tart) List(ctx context.Context) ([]Info, error) {
	out, err := t.run(ctx, "list", "--format", "json")
	if err != nil {
		return nil, err
	}
	var vms []Info
	if err := json.Unmarshal([]byte(out), &vms); err != nil {
		return nil, fmt.Errorf("tart list: %w", err)
	}
	return vms, nil
}

// Exists reports whether a local VM with this name exists.
func (t *Tart) Exists(ctx context.Context, name string) (bool, error) {
	vms, err := t.List(ctx)
	if err != nil {
		return false, err
	}
	for _, v := range vms {
		if v.Source == "local" && v.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// Clone copies a VM (an APFS clone, so it is fast and small).
func (t *Tart) Clone(ctx context.Context, src, dst string) error {
	_, err := t.run(ctx, "clone", src, dst)
	return err
}

// Set changes VM settings.
func (t *Tart) Set(ctx context.Context, name string, s Settings) error {
	args := []string{"set", name}
	if s.CPU > 0 {
		args = append(args, "--cpu", strconv.Itoa(s.CPU))
	}
	if s.MemoryMB > 0 {
		args = append(args, "--memory", strconv.Itoa(s.MemoryMB))
	}
	if s.MAC != "" {
		args = append(args, "--mac", s.MAC)
	}
	if len(args) == 2 {
		return nil
	}
	_, err := t.run(ctx, args...)
	return err
}

// IP returns the VM's address, waiting up to wait for one. For a VM reusing
// a MAC address this may be the previous DHCP lease, so callers must confirm
// the VM answers before trusting it.
func (t *Tart) IP(ctx context.Context, name string, wait time.Duration) (string, error) {
	out, err := t.run(ctx, "ip", name, "--wait", strconv.Itoa(int(wait.Seconds())))
	if err != nil {
		return "", err
	}
	ip := strings.TrimSpace(out)
	if ip == "" {
		return "", fmt.Errorf("tart ip %s: no address", name)
	}
	return ip, nil
}

// Stop shuts the VM down, forcefully after timeout.
func (t *Tart) Stop(ctx context.Context, name string, timeout time.Duration) error {
	_, err := t.run(ctx, "stop", name, "--timeout", strconv.Itoa(int(timeout.Seconds())))
	return err
}

// Rename renames a local VM.
func (t *Tart) Rename(ctx context.Context, from, to string) error {
	_, err := t.run(ctx, "rename", from, to)
	return err
}

// Stamp returns a string that changes whenever the local VM is recreated or
// its disk or settings are written: the size and modification time of its
// config and disk files. It is how tasuki notices that a base image was
// rebuilt under the same name.
func Stamp(name string) (string, error) {
	var parts []string
	for _, f := range []string{"config.json", "disk.img"} {
		st, err := statVMFile(name, f)
		if err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf("%s:%d:%d", f, st.Size(), st.ModTime().UnixNano()))
	}
	return strings.Join(parts, ","), nil
}

// ModTime returns when the local VM's disk was last written.
func ModTime(name string) (time.Time, error) {
	st, err := statVMFile(name, "disk.img")
	if err != nil {
		return time.Time{}, err
	}
	return st.ModTime(), nil
}

func statVMFile(name, file string) (os.FileInfo, error) {
	home, err := tartHome()
	if err != nil {
		return nil, err
	}
	if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return nil, fmt.Errorf("not a local VM name: %q", name)
	}
	st, err := os.Stat(filepath.Join(home, "vms", name, file))
	if err != nil {
		return nil, fmt.Errorf("local VM %s: %w", name, err)
	}
	return st, nil
}

// Delete removes a local VM.
func (t *Tart) Delete(ctx context.Context, name string) error {
	_, err := t.run(ctx, "delete", name)
	return err
}

// Process is a running `tart run`.
type Process struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
	out  *tailBuffer
}

// Start boots the VM headless in the background. The process gets its own
// process group so a Ctrl-C meant for tasuki does not kill VMs before
// tasuki has cleaned them up.
func (t *Tart) Start(name string, dirs []Dir) (*Process, error) {
	args := []string{"run", name, "--no-graphics", "--no-audio", "--no-clipboard"}
	for _, d := range dirs {
		spec := d.Name + ":" + d.HostPath
		if d.ReadOnly {
			spec += ":ro"
		}
		args = append(args, "--dir="+spec)
	}
	cmd := exec.Command(t.path, args...)
	cmd.Env = t.env
	cmd.Dir = "/"
	out := &tailBuffer{max: 8 * 1024}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Don't wait forever for output pipes held open by leftover children.
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tart run: %w", err)
	}
	p := &Process{cmd: cmd, done: make(chan struct{}), out: out}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// Done is closed when the process has exited.
func (p *Process) Done() <-chan struct{} { return p.done }

// Err is the exit error; valid after Done is closed.
func (p *Process) Err() error { return p.err }

// Output returns the last few KB of the process output.
func (p *Process) Output() string { return p.out.String() }

// Kill force-kills the process.
func (p *Process) Kill() { _ = p.cmd.Process.Kill() }

type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = append([]byte(nil), t.b[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.b))
}

// FreeBytes returns the space available to the user on the volume that holds
// Tart's VMs ($TART_HOME, or ~/.tart).
func FreeBytes() (uint64, error) {
	dir, err := tartHome()
	if err != nil {
		return 0, err
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// tartHome is where Tart keeps its VMs: $TART_HOME, or ~/.tart.
func tartHome() (string, error) {
	if dir := os.Getenv("TART_HOME"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".tart"), nil
}
