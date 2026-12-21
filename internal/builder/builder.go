// Package builder makes an image from a recipe: it clones the base image,
// runs the recipe's setup.sh in it, seals it (only tasuki's key may log in,
// no SSH passwords), shuts it down, checks that a clone of it boots and
// answers, and only then gives it its final name.
package builder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bettalab-me/tasuki/internal/machine"
	"github.com/bettalab-me/tasuki/internal/names"
	"github.com/bettalab-me/tasuki/internal/recipe"
	"github.com/bettalab-me/tasuki/internal/scheduler"
)

// Driver is the part of the Tart driver a build needs.
type Driver interface {
	Exists(ctx context.Context, name string) (bool, error)
	Rename(ctx context.Context, from, to string) error
	Stop(ctx context.Context, name string, timeout time.Duration) error
	Delete(ctx context.Context, name string) error
}

// Builder builds one image at a time per call; it is safe for concurrent use.
type Builder struct {
	Driver    Driver
	Launcher  machine.Launcher
	Scheduler *scheduler.Scheduler
	// AuthorizedKey is tasuki's public key in authorized_keys format.
	AuthorizedKey string
	SSHUser       string // host.ssh_user (validated by the config package)
	RunnerDir     string // in the guest, as host.runner_dir
	LogDir        string
	KeepLogs      int // build logs kept per recipe; 0 means 10
	Log           *slog.Logger

	mu     sync.Mutex
	active map[string]bool // VMs of builds in progress
}

// Job is one image to build.
type Job struct {
	Recipe       *recipe.Recipe
	BaseImage    string        // local Tart VM to start from
	Image        string        // final image name
	SetupTimeout time.Duration // limit for setup.sh
	// Started, if set, is called once the build has its host slot, before
	// anything is cloned. An error stops the build (for example because the
	// base changed while the build waited).
	Started func() error
}

// Result tells how a build went.
type Result struct {
	LogPath string
	Took    time.Duration
}

// AuthorizedKey returns the authorized_keys line for a private key's signer.
func AuthorizedKey(pub ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

// Has reports whether name is a VM of a build in progress.
func (b *Builder) Has(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.active[name]
}

// Active returns the VMs of builds in progress.
func (b *Builder) Active() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.active))
	for n := range b.active {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (b *Builder) setActive(on bool, vms ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active == nil {
		b.active = map[string]bool{}
	}
	for _, n := range vms {
		if on {
			b.active[n] = true
		} else {
			delete(b.active, n)
		}
	}
}

// Build makes j.Image. It takes a host slot for as long as it runs. On
// failure nothing it created is left behind.
func (b *Builder) Build(ctx context.Context, j Job) (Result, error) {
	begin := time.Now()
	tmp, check := j.Image+names.BuildSuffix, j.Image+names.VerifySuffix
	log := b.Log.With("recipe", j.Recipe.Name, "image", j.Image)

	logf, logPath, err := b.openLog(j.Recipe.Name)
	if err != nil {
		return Result{}, err
	}
	defer logf.Close()
	res := Result{LogPath: logPath}
	step := func(format string, a ...any) {
		fmt.Fprintf(logf, "\n== %s  %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
	}
	step("building %s for recipe %s (files %s) from %s", j.Image, j.Recipe.Name, j.Recipe.Hash[:12], j.BaseImage)

	b.setActive(true, tmp, check)
	defer b.setActive(false, tmp, check)

	slot, err := b.Scheduler.Acquire(ctx, "build "+j.Recipe.Name)
	if err != nil {
		return res, err
	}
	defer slot.Release()
	if j.Started != nil {
		if err := j.Started(); err != nil {
			step("not started: %v", err)
			return res, err
		}
	}

	// Leftovers of an earlier attempt carry the same names; they are ours.
	for _, n := range []string{tmp, check} {
		if err := b.deleteIfExists(n); err != nil {
			return res, err
		}
	}
	if ok, err := b.Driver.Exists(ctx, j.Image); err != nil {
		return res, err
	} else if ok {
		return res, fmt.Errorf("image %s already exists", j.Image)
	}

	err = b.build(ctx, j, slot.ID, tmp, check, step, logf, log)
	res.Took = time.Since(begin).Round(time.Second)
	if err != nil {
		step("FAILED after %s: %v", res.Took, err)
		_ = b.deleteIfExists(tmp)
		return res, err
	}
	step("done in %s", res.Took)
	return res, nil
}

func (b *Builder) build(ctx context.Context, j Job, slot int, tmp, check string, step func(string, ...any), out io.Writer, log *slog.Logger) error {
	step("cloning and booting %s", j.BaseImage)
	m, err := b.Launcher.Boot(ctx, machine.Spec{
		Name:         tmp,
		Image:        j.BaseImage,
		Slot:         slot,
		CPU:          j.Recipe.CPU,
		MemGB:        j.Recipe.MemoryGB,
		KeepHostname: true,
	})
	if err != nil {
		return fmt.Errorf("boot %s: %w", j.BaseImage, err)
	}
	poweredOff := false
	defer func() {
		if !poweredOff {
			dctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := m.Destroy(dctx); err != nil {
				log.Error("could not delete build VM", "vm", tmp, "error", err)
			}
		}
	}()

	step("copying the recipe into the VM")
	var tarball bytes.Buffer
	if err := j.Recipe.WriteTar(&tarball); err != nil {
		return err
	}
	if err := b.exec(ctx, m, 5*time.Minute, `rm -rf ~/.tasuki-recipe && mkdir -m 700 ~/.tasuki-recipe && tar -x -C ~/.tasuki-recipe -f -`, &tarball, out); err != nil {
		return fmt.Errorf("copy recipe: %w", err)
	}

	step("running setup.sh (time limit %s)", j.SetupTimeout)
	sctx, cancel := context.WithTimeout(ctx, j.SetupTimeout)
	err = runLogged(sctx, m, `cd ~/.tasuki-recipe && TASUKI_RECIPE=`+shellQuote(j.Recipe.Name)+` exec /bin/zsh -lc ./setup.sh </dev/null`, nil, out)
	timedOut := errors.Is(sctx.Err(), context.DeadlineExceeded)
	cancel()
	switch {
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case err != nil && timedOut:
		return fmt.Errorf("setup.sh did not finish within %s", j.SetupTimeout)
	case err != nil:
		return fmt.Errorf("setup.sh failed: %w", err)
	}

	step("sealing: tasuki's key only, no SSH passwords, runner present")
	if err := b.exec(ctx, m, 3*time.Minute, sealScript(b.SSHUser, b.RunnerDir), strings.NewReader(b.AuthorizedKey+"\n"), out); err != nil {
		return fmt.Errorf("seal image: %w", err)
	}

	step("shutting down")
	if err := m.PowerOff(ctx); err != nil {
		return fmt.Errorf("shut down: %w", err)
	}
	poweredOff = true

	step("checking that a clone boots and answers")
	v, err := b.Launcher.Boot(ctx, machine.Spec{Name: check, Image: tmp, Slot: slot, KeepHostname: true})
	if err != nil {
		return fmt.Errorf("check boot: %w", err)
	}
	verr := b.exec(ctx, v, time.Minute, "test -x "+b.RunnerDir+"/run.sh", nil, out)
	dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Minute)
	derr := v.Destroy(dctx)
	dcancel()
	if verr != nil {
		return fmt.Errorf("check: runner not found in %s: %w", b.RunnerDir, verr)
	}
	if derr != nil {
		return fmt.Errorf("delete check VM: %w", derr)
	}

	if err := b.Driver.Rename(ctx, tmp, j.Image); err != nil {
		return err
	}
	return nil
}

func (b *Builder) exec(ctx context.Context, m machine.Machine, limit time.Duration, cmd string, stdin io.Reader, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return runLogged(ctx, m, cmd, stdin, out)
}

// runLogged runs cmd with its output going to out, and adds the last line
// of output to an error, so that `tasuki status` shows why a step failed.
func runLogged(ctx context.Context, m machine.Machine, cmd string, stdin io.Reader, out io.Writer) error {
	var tail tailWriter
	err := m.Exec(ctx, cmd, stdin, io.MultiWriter(out, &tail))
	if err != nil {
		if last := tail.lastLine(); last != "" {
			return fmt.Errorf("%w (last output: %s)", err, last)
		}
	}
	return err
}

// tailWriter keeps the end of what is written to it.
type tailWriter struct{ b []byte }

func (t *tailWriter) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - 4096; over > 0 {
		t.b = t.b[over:]
	}
	return len(p), nil
}

func (t *tailWriter) lastLine() string {
	lines := strings.Split(strings.TrimSpace(string(t.b)), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if len(last) > 300 {
		last = last[:300] + "…"
	}
	return last
}

// sealScript re-applies what tasuki needs from every image, whatever
// setup.sh changed: only sshUser may log in over SSH, only with tasuki's key
// (read from stdin), never with a password; and the runner is where tasuki
// expects it. It then asks sshd for the settings it would really use for
// that user, because a setup.sh with sudo could have placed settings that
// sshd reads first; such an image is refused. sshUser and runnerDir are
// validated by the config package (no shell metacharacters).
func sealScript(sshUser, runnerDir string) string {
	return `set -e
rm -rf ~/.tasuki-recipe
test -x ` + runnerDir + `/run.sh || { echo "the GitHub Actions runner is missing from ` + runnerDir + `" >&2; exit 1; }
IFS= read -r key
install -d -m 700 ~/.ssh
printf '%s\n' "$key" > ~/.ssh/authorized_keys
chmod 600 ~/.ssh/authorized_keys
rm -f ~/.ssh/authorized_keys2
sudo -n tee /etc/ssh/sshd_config.d/000-tasuki.conf >/dev/null <<'EOF'
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
AuthenticationMethods publickey
AuthorizedKeysFile .ssh/authorized_keys
AuthorizedKeysCommand none
AllowUsers ` + sshUser + `
EOF
sudo -n /usr/sbin/sshd -t
eff=$(sudo -n /usr/sbin/sshd -T -C user=` + sshUser + `,host=tasuki,addr=192.168.64.1,laddr=192.168.64.2,lport=22)
for want in "passwordauthentication no" "kbdinteractiveauthentication no" "permitrootlogin no" \
    "authenticationmethods publickey" "authorizedkeysfile .ssh/authorized_keys" \
    "authorizedkeyscommand none" "allowusers ` + sshUser + `"; do
  if ! printf '%s\n' "$eff" | grep -qix "$want"; then
    echo "sshd does not use \"$want\": setup.sh changed the SSH configuration in a way tasuki cannot override" >&2
    exit 1
  fi
done
sync
echo sealed`
}

func (b *Builder) deleteIfExists(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ok, err := b.Driver.Exists(ctx, name)
	if err != nil || !ok {
		return err
	}
	_ = b.Driver.Stop(ctx, name, 2*time.Second)
	if err := b.Driver.Delete(ctx, name); err != nil {
		return fmt.Errorf("delete leftover VM %s: %w", name, err)
	}
	return nil
}

// openLog creates a new build log and removes the oldest ones of the recipe.
func (b *Builder) openLog(recipeName string) (*os.File, string, error) {
	if err := os.MkdirAll(b.LogDir, 0o700); err != nil {
		return nil, "", err
	}
	path := filepath.Join(b.LogDir, fmt.Sprintf("%s-%s.log", recipeName, time.Now().Format("20060102-150405")))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, "", err
	}
	keep := b.KeepLogs
	if keep <= 0 {
		keep = 10
	}
	old, _ := filepath.Glob(filepath.Join(b.LogDir, recipeName+"-*.log"))
	var mine []string
	for _, p := range old {
		// "<recipe>-YYYYMMDD-HHMMSS.log" only, so recipe "a" never
		// matches the logs of recipe "a-b".
		if logStampRe.MatchString(strings.TrimPrefix(filepath.Base(p), recipeName+"-")) {
			mine = append(mine, p)
		}
	}
	sort.Strings(mine)
	for len(mine) > keep {
		if mine[0] != path {
			_ = os.Remove(mine[0])
		}
		mine = mine[1:]
	}
	return f, path, nil
}

var logStampRe = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}\.log$`)

// Tail returns the last n lines of a build log, for error messages.
func Tail(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
