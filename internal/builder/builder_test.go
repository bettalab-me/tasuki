package builder

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bettalab-me/tasuki/internal/guest"
	"github.com/bettalab-me/tasuki/internal/machine"
	"github.com/bettalab-me/tasuki/internal/recipe"
	"github.com/bettalab-me/tasuki/internal/scheduler"
)

// fakeHost is a Tart host with VMs by name.
type fakeHost struct {
	mu       sync.Mutex
	vms      map[string]bool
	execs    []string
	failCmd  string // Exec fails for commands containing this
	blockCmd string // Exec blocks until ctx ends for commands containing this
	booted   []machine.Spec
	stdin    []string
}

func (h *fakeHost) Exists(_ context.Context, name string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.vms[name], nil
}

func (h *fakeHost) Rename(_ context.Context, from, to string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.vms[from] || h.vms[to] {
		return errors.New("rename: bad names")
	}
	delete(h.vms, from)
	h.vms[to] = true
	return nil
}

func (h *fakeHost) Stop(context.Context, string, time.Duration) error { return nil }

func (h *fakeHost) Delete(_ context.Context, name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.vms, name)
	return nil
}

func (h *fakeHost) Boot(_ context.Context, spec machine.Spec) (machine.Machine, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.vms[spec.Image] {
		return nil, errors.New("no such image " + spec.Image)
	}
	h.vms[spec.Name] = true
	h.booted = append(h.booted, spec)
	return &fakeVM{h: h, name: spec.Name}, nil
}

func (h *fakeHost) names() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for n := range h.vms {
		out = append(out, n)
	}
	return out
}

type fakeVM struct {
	h    *fakeHost
	name string
}

func (m *fakeVM) Name() string { return m.name }
func (m *fakeVM) RunRunner(context.Context, string, guest.RunnerEvents) error {
	return errors.New("not used")
}
func (m *fakeVM) Exec(ctx context.Context, cmd string, stdin io.Reader, out io.Writer) error {
	m.h.mu.Lock()
	m.h.execs = append(m.h.execs, cmd)
	fail := m.h.failCmd != "" && strings.Contains(cmd, m.h.failCmd)
	block := m.h.blockCmd != "" && strings.Contains(cmd, m.h.blockCmd)
	m.h.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		m.h.mu.Lock()
		m.h.stdin = append(m.h.stdin, string(b))
		m.h.mu.Unlock()
	}
	io.WriteString(out, "output of "+cmd[:min(len(cmd), 20)]+"\n")
	if fail {
		return errors.New("exit status 1")
	}
	return nil
}
func (m *fakeVM) PowerOff(context.Context) error { return nil }
func (m *fakeVM) Destroy(ctx context.Context) error {
	return m.h.Delete(ctx, m.name)
}

func testRecipe(t *testing.T) *recipe.Recipe {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "app-foo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, data := range map[string]string{recipe.SpecFile: "base = \"xcode\"\n", recipe.SetupFile: "echo hi\n"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r, err := recipe.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func newBuilder(t *testing.T, h *fakeHost, sched *scheduler.Scheduler) *Builder {
	return &Builder{
		Driver: h, Launcher: h, Scheduler: sched,
		AuthorizedKey: "ssh-ed25519 AAAAtest tasuki",
		SSHUser:       "admin",
		RunnerDir:     "~/actions-runner",
		LogDir:        t.TempDir(),
		Log:           slog.New(slog.DiscardHandler),
	}
}

func TestBuild(t *testing.T) {
	h := &fakeHost{vms: map[string]bool{"xcode": true}}
	sched := scheduler.New(2, nil, nil)
	b := newBuilder(t, h, sched)
	r := testRecipe(t)
	res, err := b.Build(context.Background(), Job{Recipe: r, BaseImage: "xcode", Image: "tasuki-recipe.app-foo.abc", SetupTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	vms := h.names()
	if len(vms) != 2 || !h.vms["tasuki-recipe.app-foo.abc"] || !h.vms["xcode"] {
		t.Errorf("VMs after build: %v", vms)
	}
	if len(h.booted) != 2 || h.booted[0].Image != "xcode" || h.booted[1].Image != "tasuki-recipe.app-foo.abc.build" {
		t.Errorf("boots: %+v", h.booted)
	}
	if h.booted[0].Slot != h.booted[1].Slot {
		t.Error("the check VM should use the build's slot")
	}
	if !h.booted[0].KeepHostname {
		t.Error("the build VM was renamed; its name would end up in the image")
	}
	joined := strings.Join(h.execs, "\n")
	for _, want := range []string{"tar -x", "./setup.sh", "authorized_keys", "PasswordAuthentication no", "AllowUsers admin", "sshd -T -C user=admin", "test -x ~/actions-runner/run.sh"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no command containing %q:\n%s", want, joined)
		}
	}
	if !strings.Contains(strings.Join(h.stdin, ""), "ssh-ed25519 AAAAtest tasuki") {
		t.Error("public key was not sent to the seal step")
	}
	if len(b.Active()) != 0 {
		t.Errorf("active after build: %v", b.Active())
	}
	if len(sched.Snapshot().Held) != 0 {
		t.Error("slot not released")
	}
	log, _ := os.ReadFile(res.LogPath)
	if !strings.Contains(string(log), "done in") {
		t.Errorf("log:\n%s", log)
	}
}

func TestBuildFailureLeavesNothing(t *testing.T) {
	for failing, want := range map[string]string{
		"./setup.sh":      "setup.sh failed",
		"authorized_keys": "seal image",
		"test -x":         "seal image",
	} {
		h := &fakeHost{vms: map[string]bool{"xcode": true}, failCmd: failing}
		b := newBuilder(t, h, scheduler.New(2, nil, nil))
		res, err := b.Build(context.Background(), Job{Recipe: testRecipe(t), BaseImage: "xcode", Image: "img", SetupTimeout: time.Minute})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %v, want %q", failing, err, want)
		}
		if !strings.Contains(err.Error(), "(last output: ") {
			t.Errorf("%s: the error does not show the last output line: %v", failing, err)
		}
		if vms := h.names(); len(vms) != 1 {
			t.Errorf("%s: VMs left: %v", failing, vms)
		}
		if log, _ := os.ReadFile(res.LogPath); !strings.Contains(string(log), "FAILED") {
			t.Errorf("%s: log:\n%s", failing, log)
		}
	}
}

func TestBuildRemovesLeftoversAndRefusesExistingImage(t *testing.T) {
	h := &fakeHost{vms: map[string]bool{"xcode": true, "img.build": true, "img.verify": true}}
	b := newBuilder(t, h, scheduler.New(2, nil, nil))
	if _, err := b.Build(context.Background(), Job{Recipe: testRecipe(t), BaseImage: "xcode", Image: "img", SetupTimeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if h.vms["img.build"] || h.vms["img.verify"] || !h.vms["img"] {
		t.Errorf("VMs: %v", h.names())
	}
	if _, err := b.Build(context.Background(), Job{Recipe: testRecipe(t), BaseImage: "xcode", Image: "img", SetupTimeout: time.Minute}); err == nil {
		t.Error("rebuilt an existing image")
	}
}

func TestOpenLogKeepsTheNewest(t *testing.T) {
	b := &Builder{LogDir: t.TempDir(), KeepLogs: 2}
	for _, n := range []string{"a-20260101-000000.log", "a-20260102-000000.log", "a-20260103-000000.log", "a-b-20260101-000000.log"} {
		if err := os.WriteFile(filepath.Join(b.LogDir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, path, err := b.openLog("a")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	left, _ := filepath.Glob(filepath.Join(b.LogDir, "*.log"))
	want := map[string]bool{"a-20260103-000000.log": true, filepath.Base(path): true, "a-b-20260101-000000.log": true}
	if len(left) != len(want) {
		t.Fatalf("left: %v", left)
	}
	for _, l := range left {
		if !want[filepath.Base(l)] {
			t.Errorf("unexpected log kept: %s", l)
		}
	}
}

func TestSetupTimeout(t *testing.T) {
	h := &fakeHost{vms: map[string]bool{"xcode": true}, blockCmd: "./setup.sh"}
	b := newBuilder(t, h, scheduler.New(2, nil, nil))
	_, err := b.Build(context.Background(), Job{Recipe: testRecipe(t), BaseImage: "xcode", Image: "img", SetupTimeout: 50 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "did not finish within 50ms") {
		t.Fatalf("err = %v", err)
	}
	if vms := h.names(); len(vms) != 1 {
		t.Errorf("VMs left: %v", vms)
	}
}

func TestStartedHookCanStopTheBuild(t *testing.T) {
	h := &fakeHost{vms: map[string]bool{"xcode": true}}
	sched := scheduler.New(2, nil, nil)
	b := newBuilder(t, h, sched)
	stop := errors.New("base changed")
	_, err := b.Build(context.Background(), Job{Recipe: testRecipe(t), BaseImage: "xcode", Image: "img",
		SetupTimeout: time.Minute, Started: func() error { return stop }})
	if !errors.Is(err, stop) {
		t.Fatalf("err = %v", err)
	}
	if len(h.booted) != 0 || len(sched.Snapshot().Held) != 0 {
		t.Errorf("booted %v, slots held %v", h.booted, sched.Snapshot().Held)
	}
}
