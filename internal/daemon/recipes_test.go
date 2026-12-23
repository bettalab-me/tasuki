package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bettalab-me/tasuki/internal/builder"
	"github.com/bettalab-me/tasuki/internal/config"
	"github.com/bettalab-me/tasuki/internal/pool"
	"github.com/bettalab-me/tasuki/internal/vm"
)

type fakePool struct {
	mu       sync.Mutex
	pc       config.Pool
	draining bool
	active   int
	stopped  bool
	setID    int
}

func (p *fakePool) Update(pc config.Pool) { p.mu.Lock(); p.pc = pc; p.mu.Unlock() }
func (p *fakePool) SetDraining(on bool)   { p.mu.Lock(); p.draining = on; p.mu.Unlock() }
func (p *fakePool) ActiveVMs() int        { p.mu.Lock(); defer p.mu.Unlock(); return p.active }
func (p *fakePool) Has(string) bool       { return false }
func (p *fakePool) Snapshot() pool.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return pool.Status{Name: p.pc.Name, Image: p.pc.Image}
}
func (p *fakePool) Shutdown(context.Context) error { return nil }
func (p *fakePool) image() string                  { p.mu.Lock(); defer p.mu.Unlock(); return p.pc.Image }

type world struct {
	t           *testing.T
	dir         string // recipes directory
	mu          sync.Mutex
	vms         map[string]vm.Info
	stamps      map[string]string
	pools       map[string]*fakePool
	builds      []builder.Job
	failing     bool
	deleted     []string
	now         time.Time
	deletedSets []int
	times       map[string]time.Time
	gate        chan struct{}
	m           *recipeManager
}

func newWorld(t *testing.T, static ...config.Pool) *world {
	w := &world{
		t:      t,
		dir:    t.TempDir(),
		vms:    map[string]vm.Info{"xcode-26.6": {Name: "xcode-26.6", Source: "local"}},
		stamps: map[string]string{"xcode-26.6": "s1"},
		pools:  map[string]*fakePool{},
		now:    time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC),
	}
	nextID := 100
	deps := recipeDeps{
		sync: func(context.Context) (string, string, error) { return w.dir, "rev1", nil },
		ensureSet: func(_ context.Context, pc config.Pool) (int, error) {
			nextID++
			return nextID, nil
		},
		startPool: func(pc config.Pool, id int) recipePool {
			p := &fakePool{pc: pc, setID: id}
			w.mu.Lock()
			w.pools[pc.Name] = p
			w.mu.Unlock()
			return p
		},
		stopPool: func(rp recipePool) { rp.(*fakePool).stopped = true },
		deleteSet: func(_ context.Context, id int) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.deletedSets = append(w.deletedSets, id)
			return nil
		},
		list: func(context.Context) ([]vm.Info, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			var out []vm.Info
			for _, v := range w.vms {
				out = append(out, v)
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
			return out, nil
		},
		stamp: func(name string) (string, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if s, ok := w.stamps[name]; ok {
				return s, nil
			}
			return "", errors.New("no such VM")
		},
		deleteVM: func(_ context.Context, name string) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			delete(w.vms, name)
			w.deleted = append(w.deleted, name)
			return nil
		},
		build: func(ctx context.Context, j builder.Job) (builder.Result, error) {
			w.mu.Lock()
			gate := w.gate
			w.mu.Unlock()
			if gate != nil { // the build waits for a slot
				select {
				case <-gate:
				case <-ctx.Done():
					return builder.Result{}, ctx.Err()
				}
			}
			if j.Started != nil {
				if err := j.Started(); err != nil {
					return builder.Result{}, err
				}
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			w.builds = append(w.builds, j)
			if w.failing {
				return builder.Result{LogPath: "/logs/x.log"}, errors.New("setup.sh failed")
			}
			w.vms[j.Image] = vm.Info{Name: j.Image, Source: "local"}
			return builder.Result{LogPath: "/logs/x.log", Took: time.Minute}, nil
		},
		building: func(string) bool { return false },
		imageTime: func(name string) (time.Time, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if t, ok := w.times[name]; ok {
				return t, nil
			}
			if _, ok := w.vms[name]; ok {
				return time.Time{}, nil
			}
			return time.Time{}, errors.New("no such VM")
		},
	}
	cfg := config.Recipes{
		Subdir:       ".",
		PollInterval: config.Duration{Duration: time.Minute},
		MaxBuildTime: config.Duration{Duration: time.Hour},
		Bases:        map[string]string{"xcode-26.6": "xcode-26.6"},
	}
	host := config.Host{MaxMacOSVMs: 2, VMNamePrefix: "tasuki"}
	w.m = newRecipeManager(cfg, host, static, []string{"key"}, deps, slog.New(slog.DiscardHandler))
	w.m.now = func() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.now }
	return w
}

func (w *world) recipe(name, spec, setup string) {
	w.t.Helper()
	d := filepath.Join(w.dir, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "recipe.toml"), []byte(spec), 0o644); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "setup.sh"), []byte(setup), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// tick runs one round and waits for the build it started.
func (w *world) tick() {
	w.m.tick(context.Background())
	w.m.buildWG.Wait()
}

func (w *world) advance(d time.Duration) { w.mu.Lock(); w.now = w.now.Add(d); w.mu.Unlock() }

func (w *world) buildCount() int { w.mu.Lock(); defer w.mu.Unlock(); return len(w.builds) }

func (w *world) hasVM(name string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.vms[name]
	return ok
}

func TestRecipeGetsPoolAndImage(t *testing.T) {
	w := newWorld(t)
	w.recipe("app-foo", "base = \"xcode-26.6\"\ncpu = 6\nmax_runners = 1\n", "echo hi")
	w.tick()

	p := w.pools["app-foo"]
	if p == nil {
		t.Fatal("no pool for the recipe")
	}
	if w.buildCount() != 1 {
		t.Fatalf("builds = %d", w.buildCount())
	}
	img := w.builds[0].Image
	if !strings.HasPrefix(img, "tasuki-recipe.app-foo.") || w.builds[0].BaseImage != "xcode-26.6" {
		t.Errorf("build job = %+v", w.builds[0])
	}
	if p.image() != img {
		t.Errorf("pool image = %q, want %q", p.image(), img)
	}
	if p.pc.CPU != 6 || p.pc.MaxRunners != 1 || p.pc.MaxJobDuration.Duration != 6*time.Hour {
		t.Errorf("pool config = %+v", p.pc)
	}

	// Nothing changed: no new build.
	w.tick()
	if w.buildCount() != 1 {
		t.Errorf("rebuilt without a change")
	}
	st := w.m.Status()
	if len(st.Recipes) != 1 || st.Recipes[0].Image != img || st.Recipes[0].Building {
		t.Errorf("status = %+v", st.Recipes)
	}
}

func TestHeadStartComesFromTheHostsConfig(t *testing.T) {
	w := newWorld(t)
	w.m.cfg.HeadStart = map[string]config.Duration{
		"app-foo": {Duration: 15 * time.Minute},
		"no-such": {Duration: time.Hour},
	}
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo hi")
	w.recipe("app-bar", "base = \"xcode-26.6\"\n", "echo hi")
	w.recipe("app-pushy", "base = \"xcode-26.6\"\nhead_start = \"1h\"\n", "echo hi")
	w.tick()
	w.tick()
	for name, want := range map[string]time.Duration{"app-foo": 15 * time.Minute, "app-bar": 0} {
		if p := w.pools[name]; p == nil || p.pc.HeadStart.Duration != want {
			t.Errorf("%s: %+v, want a head start of %s", name, p, want)
		}
	}
	if w.pools["app-pushy"] != nil {
		t.Error("a recipe gave itself a head start")
	}

	// The image does not depend on it: a restart with another one builds
	// nothing.
	w2 := newWorld(t)
	w2.dir = w.dir
	for name := range w.vms {
		w2.vms[name] = vm.Info{Name: name, Source: "local"}
	}
	w2.tick()
	if n := w2.buildCount(); n != 0 {
		t.Errorf("%d images built again for another head start", n)
	}
	if p := w2.pools["app-foo"]; p == nil || p.pc.HeadStart.Duration != 0 {
		t.Errorf("app-foo: %+v, want no head start", p)
	}
}

func TestRestartUsesTheBuiltImage(t *testing.T) {
	w := newWorld(t)
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo hi")
	w.tick()
	img := w.builds[0].Image

	w2 := newWorld(t)
	w2.dir = w.dir
	w2.vms[img] = vm.Info{Name: img, Source: "local"}
	w2.tick()
	if w2.buildCount() != 0 {
		t.Error("rebuilt an image that exists")
	}
	if w2.pools["app-foo"].image() != img {
		t.Errorf("pool image = %q", w2.pools["app-foo"].image())
	}
}

func TestChangesRebuildAndOldImagesGo(t *testing.T) {
	w := newWorld(t)
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo one")
	w.tick()
	first := w.builds[0].Image

	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo two")
	w.tick()
	if w.buildCount() != 2 {
		t.Fatalf("builds = %d", w.buildCount())
	}
	second := w.builds[1].Image
	if second == first || w.pools["app-foo"].image() != second {
		t.Fatalf("pool image = %q (first %q, second %q)", w.pools["app-foo"].image(), first, second)
	}

	// The base is rebuilt: the image is rebuilt too.
	w.mu.Lock()
	w.stamps["xcode-26.6"] = "s2"
	w.mu.Unlock()
	w.tick()
	if w.buildCount() != 3 {
		t.Fatalf("builds after base change = %d", w.buildCount())
	}

	// Unused images stay for a while, then go.
	if !w.hasVM(first) {
		t.Fatal("old image deleted at once")
	}
	w.advance(imageGrace + time.Minute)
	w.tick()
	if w.hasVM(first) {
		t.Error("old image kept")
	}
	// The second image became unused only with the third build.
	if !w.hasVM(second) {
		t.Error("image deleted before its grace period")
	}
	w.advance(imageGrace + time.Minute)
	w.tick()
	if w.hasVM(second) {
		t.Error("old image kept")
	}
	if !w.hasVM(w.builds[2].Image) || !w.hasVM("xcode-26.6") {
		t.Error("deleted an image in use, or the base")
	}
}

func TestFailedBuildBacksOff(t *testing.T) {
	w := newWorld(t)
	w.failing = true
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "exit 1")
	w.tick()
	w.tick()
	if w.buildCount() != 1 {
		t.Fatalf("builds = %d, want 1 (retry waits)", w.buildCount())
	}
	st := w.m.Status().Recipes[0]
	if st.Failures != 1 || st.RetryAt == nil || st.LastError == "" || st.Image != "" {
		t.Errorf("status = %+v", st)
	}
	w.advance(11 * time.Minute)
	w.tick()
	if w.buildCount() != 2 {
		t.Fatalf("builds = %d, want a retry", w.buildCount())
	}
	// A changed recipe is tried at once.
	w.failing = false
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "exit 0")
	w.tick()
	if w.buildCount() != 3 || w.pools["app-foo"].image() == "" {
		t.Errorf("builds = %d, image %q", w.buildCount(), w.pools["app-foo"].image())
	}
}

func TestRemovedRecipeDrainsThenGoes(t *testing.T) {
	w := newWorld(t)
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo hi")
	w.tick()
	p := w.pools["app-foo"]
	img := p.image()
	p.active = 1 // a job is still running

	if err := os.RemoveAll(filepath.Join(w.dir, "app-foo")); err != nil {
		t.Fatal(err)
	}
	w.tick()
	if !p.draining || p.stopped {
		t.Fatalf("draining=%v stopped=%v", p.draining, p.stopped)
	}
	p.active = 0
	w.tick()
	if !p.stopped || len(w.m.Pools()) != 0 {
		t.Fatal("pool not stopped after its last VM")
	}
	if len(w.deletedSets) != 1 || w.deletedSets[0] != p.setID {
		t.Errorf("deleted scale sets %v, want [%d]", w.deletedSets, p.setID)
	}
	w.advance(imageGrace + time.Minute)
	w.tick()
	w.tick()
	if w.hasVM(img) {
		t.Error("image of the removed recipe kept")
	}
}

func TestRecipeConflictsAndBrokenRecipes(t *testing.T) {
	w := newWorld(t, config.Pool{Name: "macos-26-xcode-26.6", Image: "xcode-26.6"})
	w.recipe("macos-26-xcode-26.6", "base = \"xcode-26.6\"\n", "")
	w.recipe("macos-26-xcode-26-6", "base = \"xcode-26.6\"\n", "")
	w.recipe("other-base", "base = \"xcode-99\"\n", "")
	w.recipe("good", "base = \"xcode-26.6\"\n", "")
	w.tick()
	if len(w.pools) != 1 || w.pools["good"] == nil {
		t.Fatalf("pools = %v", w.pools)
	}
	inv := w.m.Status().Invalid
	for _, n := range []string{"macos-26-xcode-26.6", "macos-26-xcode-26-6", "other-base"} {
		if inv[n] == "" {
			t.Errorf("%s not reported as invalid: %v", n, inv)
		}
	}

	// Breaking a recipe that has a pool keeps the pool and its image.
	img := w.pools["good"].image()
	w.recipe("good", "base = \"xcode-26.6\"\nbogus = 1\n", "")
	w.tick()
	if p := w.pools["good"]; p.draining || p.image() != img || w.buildCount() != 1 {
		t.Errorf("broken recipe: draining=%v image=%q builds=%d", p.draining, p.image(), w.buildCount())
	}
	if st := w.m.Status().Recipes[0]; st.Invalid == "" {
		t.Errorf("status does not show the broken recipe: %+v", st)
	}
}

func TestNoBuildWhileTheBaseIsMissingOrRunning(t *testing.T) {
	w := newWorld(t)
	w.vms["xcode-26.6"] = vm.Info{Name: "xcode-26.6", Source: "local", Running: true}
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "")
	w.tick()
	if w.buildCount() != 0 {
		t.Fatal("built on a running base")
	}
	if st := w.m.Status().Recipes[0]; !strings.Contains(st.WantError, "running") {
		t.Errorf("status = %+v", st)
	}
	w.mu.Lock()
	delete(w.vms, "xcode-26.6")
	w.mu.Unlock()
	w.tick()
	if w.buildCount() != 0 {
		t.Fatal("built without a base")
	}
	w.mu.Lock()
	w.vms["xcode-26.6"] = vm.Info{Name: "xcode-26.6", Source: "local"}
	w.mu.Unlock()
	w.tick()
	if w.buildCount() != 1 {
		t.Fatal("no build once the base is back")
	}
}

func TestLeftoversAndDraining(t *testing.T) {
	w := newWorld(t)
	w.vms["tasuki-recipe.gone.0123456789ab.build"] = vm.Info{Name: "tasuki-recipe.gone.0123456789ab.build", Source: "local"}
	w.vms["tasuki-recipe.gone.0123456789ab"] = vm.Info{Name: "tasuki-recipe.gone.0123456789ab", Source: "local"}
	w.vms["unrelated"] = vm.Info{Name: "unrelated", Source: "local"}
	w.m.SetDraining(true)
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "")
	w.tick()
	if w.hasVM("tasuki-recipe.gone.0123456789ab.build") {
		t.Error("build leftover kept")
	}
	if !w.hasVM("tasuki-recipe.gone.0123456789ab") || !w.hasVM("unrelated") {
		t.Error("deleted an image at once, or a VM that is not tasuki's")
	}
	if w.buildCount() != 0 || !w.pools["app-foo"].draining {
		t.Errorf("draining: builds=%d pool draining=%v", w.buildCount(), w.pools["app-foo"].draining)
	}
	w.m.SetDraining(false)
	w.tick()
	if w.buildCount() != 1 || w.pools["app-foo"].draining {
		t.Errorf("after resume: builds=%d pool draining=%v", w.buildCount(), w.pools["app-foo"].draining)
	}
}

func TestRecipesDirMustStayInTheCheckout(t *testing.T) {
	w := newWorld(t)
	outside := t.TempDir()
	d := filepath.Join(outside, "sneaky")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, data := range map[string]string{"recipe.toml": "base = \"xcode-26.6\"\n", "setup.sh": ""} {
		if err := os.WriteFile(filepath.Join(d, f), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(w.dir, "linked")); err != nil {
		t.Fatal(err)
	}
	w.m.cfg.Subdir = "linked"
	w.tick()
	if len(w.pools) != 0 || w.buildCount() != 0 {
		t.Fatalf("used recipes from outside the checkout: pools=%v", w.pools)
	}
	if _, err := insideDir(w.dir, "."); err != nil {
		t.Errorf("the checkout itself: %v", err)
	}
	if _, err := insideDir(w.dir, "missing"); err != nil {
		t.Errorf("a missing subdir is not an escape: %v", err)
	}
}

func TestBrokenRecipeKeepsItsImageAfterARestart(t *testing.T) {
	w := newWorld(t)
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo hi")
	w.tick()
	img := w.builds[0].Image

	w2 := newWorld(t)
	w2.dir = w.dir
	w2.vms[img] = vm.Info{Name: img, Source: "local"}
	w2.recipe("app-foo", "base = \"xcode-26.6\"\nbogus = 1\n", "echo hi")
	w2.tick()
	w2.advance(imageGrace + time.Minute)
	w2.tick()
	if !w2.hasVM(img) {
		t.Error("the last good image of a broken recipe was deleted")
	}
}

func TestDrainPostponesAWaitingBuild(t *testing.T) {
	w := newWorld(t)
	w.gate = make(chan struct{})
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo hi")
	w.m.tick(context.Background())
	w.m.SetDraining(true)
	w.m.buildWG.Wait()
	st := w.m.Status().Recipes[0]
	if st.Building || st.Failures != 0 || w.buildCount() != 0 {
		t.Fatalf("after drain: %+v, builds %d", st, w.buildCount())
	}
	w.mu.Lock()
	w.gate = nil
	w.mu.Unlock()
	w.m.SetDraining(false)
	w.tick()
	if w.buildCount() != 1 || w.pools["app-foo"].image() == "" {
		t.Errorf("after resume: builds %d, image %q", w.buildCount(), w.pools["app-foo"].image())
	}
}

func TestBaseChangeWhileWaitingPostponesTheBuild(t *testing.T) {
	w := newWorld(t)
	w.gate = make(chan struct{})
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo hi")
	w.m.tick(context.Background())
	w.mu.Lock()
	w.stamps["xcode-26.6"] = "rebuilt"
	gate := w.gate
	w.gate = nil
	w.mu.Unlock()
	close(gate)
	w.m.buildWG.Wait()
	if w.buildCount() != 0 {
		t.Fatal("built on a base that changed meanwhile")
	}
	w.tick()
	if w.buildCount() != 1 {
		t.Fatalf("builds = %d", w.buildCount())
	}
	if st := w.m.Status().Recipes[0]; st.Failures != 0 || st.Image != w.builds[0].Image {
		t.Errorf("status = %+v", st)
	}
}

func TestDeletedImageIsRebuilt(t *testing.T) {
	w := newWorld(t)
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo hi")
	w.tick()
	img := w.builds[0].Image
	w.mu.Lock()
	delete(w.vms, img)
	w.mu.Unlock()
	w.tick()
	if w.buildCount() != 2 || w.builds[1].Image != img || w.pools["app-foo"].image() != img {
		t.Errorf("builds %d, pool image %q", w.buildCount(), w.pools["app-foo"].image())
	}
}

func TestRestartServesTheNewestOldImage(t *testing.T) {
	w := newWorld(t)
	w.recipe("app-foo", "base = \"xcode-26.6\"\n", "echo hi")
	older, newer := "tasuki-recipe.app-foo.ffffffffffff", "tasuki-recipe.app-foo.000000000000"
	w.vms[older] = vm.Info{Name: older, Source: "local"}
	w.vms[newer] = vm.Info{Name: newer, Source: "local"}
	w.times = map[string]time.Time{older: w.now.Add(-time.Hour), newer: w.now.Add(-time.Minute)}
	w.gate = make(chan struct{}) // keep the build from finishing
	w.m.tick(context.Background())
	if got := w.pools["app-foo"].image(); got != newer {
		t.Errorf("pool image %q, want the newest %q", got, newer)
	}
	close(w.gate)
	w.m.buildWG.Wait()
}

func TestRecipeCannotTakeAStaticLabel(t *testing.T) {
	w := newWorld(t, config.Pool{Name: "macos", Image: "xcode-26.6", Labels: []string{"xcode-26"}})
	w.recipe("xcode-26", "base = \"xcode-26.6\"\n", "")
	w.tick()
	if len(w.pools) != 0 || w.m.Status().Invalid["xcode-26"] == "" {
		t.Errorf("pools %v, invalid %v", w.pools, w.m.Status().Invalid)
	}
}
