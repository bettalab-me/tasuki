package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bettalab-me/tasuki/internal/builder"
	"github.com/bettalab-me/tasuki/internal/config"
	"github.com/bettalab-me/tasuki/internal/control"
	"github.com/bettalab-me/tasuki/internal/gitsync"
	"github.com/bettalab-me/tasuki/internal/names"
	"github.com/bettalab-me/tasuki/internal/pool"
	"github.com/bettalab-me/tasuki/internal/recipe"
	"github.com/bettalab-me/tasuki/internal/vm"
)

// imageGrace is how long an image nobody uses any more is kept before it
// is deleted. A runner VM that was about to clone it has finished cloning
// by then (host.clone_timeout defaults to 5 minutes).
const imageGrace = 15 * time.Minute

// buildFormat changes when tasuki's build steps change in a way that
// existing images should be rebuilt for.
const buildFormat = "1"

// recipePool is what the manager needs from a pool (*pool.Pool).
type recipePool interface {
	Update(pc config.Pool)
	SetDraining(on bool)
	ActiveVMs() int
	Has(vm string) bool
	Snapshot() pool.Status
	Shutdown(ctx context.Context) error
}

// recipeDeps are the manager's ties to the outside world.
type recipeDeps struct {
	// sync updates the recipes and returns the directory that holds the
	// checkout (or "" if there is none yet) and its revision.
	sync func(ctx context.Context) (dir, rev string, err error)
	// ensureSet creates or updates the pool's scale set and returns its ID.
	ensureSet func(ctx context.Context, pc config.Pool) (int, error)
	// startPool starts serving a new pool; stopPool stops one that has no
	// runner VMs left.
	startPool func(pc config.Pool, scaleSetID int) recipePool
	stopPool  func(p recipePool)
	// deleteSet deletes the scale set of a removed recipe.
	deleteSet func(ctx context.Context, scaleSetID int) error
	list      func(ctx context.Context) ([]vm.Info, error)
	stamp     func(name string) (string, error)
	imageTime func(name string) (time.Time, error)
	deleteVM  func(ctx context.Context, name string) error
	build     func(ctx context.Context, j builder.Job) (builder.Result, error)
	building  func(vmName string) bool
}

// recipeManager turns recipes into pools and keeps their images built.
type recipeManager struct {
	cfg       config.Recipes
	host      config.Host
	static    []config.Pool // pools from the config file; recipes never replace them
	hashExtra []string
	deps      recipeDeps
	log       *slog.Logger
	now       func() time.Time

	kick chan struct{}

	mu         sync.Mutex
	entries    map[string]*recipeEntry
	invalid    map[string]string // recipe directory -> why it is not used
	rev        string
	lastSync   time.Time
	syncErr    string
	draining   bool
	seen       map[string]bool // recipe directories of the last good read
	unrefSince map[string]time.Time
	imageGen   uint64 // counts image switches; see reconcile

	buildBusy    bool
	buildWaiting bool // the build waits for a host slot
	buildCancel  context.CancelFunc
	buildWG      sync.WaitGroup
}

// errPostponed ends a build that should run later instead: tasuki is
// draining, or the base changed while the build waited for a slot.
var errPostponed = errors.New("build postponed")

type recipeEntry struct {
	recipe     *recipe.Recipe
	baseImage  string
	want       string // image for the current inputs ("" while unknown)
	wantErr    string
	image      string // image the pool serves ("" while none is built)
	imageGen   uint64 // recipeManager.imageGen when image was set
	pool       recipePool
	setID      int
	removing   bool
	building   string
	buildSince time.Time
	failedWant string
	failures   int
	retryAt    time.Time
	lastErr    string
	lastLog    string
	lastBuilt  time.Time
}

func newRecipeManager(cfg config.Recipes, host config.Host, static []config.Pool, hashExtra []string, deps recipeDeps, log *slog.Logger) *recipeManager {
	return &recipeManager{
		cfg:        cfg,
		host:       host,
		static:     static,
		hashExtra:  append([]string{buildFormat}, hashExtra...),
		deps:       deps,
		log:        log.With("component", "recipes"),
		now:        time.Now,
		kick:       make(chan struct{}, 1),
		entries:    map[string]*recipeEntry{},
		invalid:    map[string]string{},
		seen:       map[string]bool{},
		unrefSince: map[string]time.Time{},
	}
}

func (m *recipeManager) setImageLocked(e *recipeEntry, image string) {
	m.imageGen++
	e.image, e.imageGen = image, m.imageGen
}

// gitSource returns a sync function for recipes.git_url, or for
// recipes.local_dir.
func gitSource(cfg config.Recipes, stateDir string) func(ctx context.Context) (string, string, error) {
	if cfg.LocalDir != "" {
		return func(context.Context) (string, string, error) { return cfg.LocalDir, "", nil }
	}
	repo := &gitsync.Repo{
		URL:            cfg.GitURL,
		Branch:         cfg.GitBranch,
		Dir:            filepath.Join(stateDir, "recipes-checkout"),
		SSHKeyPath:     cfg.GitSSHKeyPath,
		KnownHostsPath: filepath.Join(stateDir, "known_hosts"),
	}
	return func(ctx context.Context) (string, string, error) {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		rev, err := repo.Sync(cctx)
		if err != nil {
			// Keep going with the last checkout, if there is one.
			if head, _ := repo.Head(ctx); head != "" {
				return repo.Dir, head, err
			}
			return "", "", err
		}
		return repo.Dir, rev, nil
	}
}

// Run checks the recipes every poll interval (sooner after a build) until
// ctx ends, then waits for a running build to clean up.
func (m *recipeManager) Run(ctx context.Context) {
	defer m.buildWG.Wait()
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.kick:
		}
		m.tick(ctx)
		t.Reset(m.cfg.PollInterval.Duration)
	}
}

func (m *recipeManager) poke() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *recipeManager) tick(ctx context.Context) {
	dir, rev, err := m.deps.sync(ctx)
	m.mu.Lock()
	if err != nil {
		if msg := err.Error(); msg != m.syncErr {
			m.log.Error("could not update the recipes", "error", err, "using_last_checkout", dir != "")
			m.syncErr = msg
		}
	} else {
		if m.syncErr != "" {
			m.log.Info("recipes can be updated again")
		}
		m.syncErr = ""
		m.lastSync = m.now()
	}
	if rev != m.rev && rev != "" {
		m.log.Info("recipes revision", "revision", rev)
		m.rev = rev
	}
	m.mu.Unlock()
	if dir == "" {
		return
	}

	var recipes []*recipe.Recipe
	var bad map[string]error
	root, err := insideDir(dir, m.cfg.Subdir)
	if err == nil {
		recipes, bad, err = recipe.Scan(root)
		if errors.Is(err, os.ErrNotExist) {
			recipes, bad, err = nil, map[string]error{}, nil // no recipes (yet)
		}
	}
	if err != nil {
		m.log.Error("could not read the recipes", "error", err)
		return
	}
	m.apply(ctx, recipes, bad)
}

// insideDir resolves dir/sub and makes sure it does not lead out of dir
// through a symbolic link in the repository.
func insideDir(dir, sub string) (string, error) {
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(filepath.Join(base, sub))
	if errors.Is(err, os.ErrNotExist) {
		return filepath.Join(base, sub), nil // Scan reports it as missing
	} else if err != nil {
		return "", err
	}
	if root != base && !strings.HasPrefix(root, base+string(filepath.Separator)) {
		return "", fmt.Errorf("%s leads outside the checkout (%s)", sub, root)
	}
	return root, nil
}

func (m *recipeManager) apply(ctx context.Context, recipes []*recipe.Recipe, bad map[string]error) {
	m.mu.Lock()
	gen := m.imageGen
	m.mu.Unlock()
	vms, err := m.deps.list(ctx)
	if err != nil {
		m.log.Error("could not list VMs", "error", err)
		return
	}
	m.reconcile(ctx, recipes, bad, vms, gen)
	m.collect(ctx, vms)
	m.startBuild(ctx)
}

// reconcile makes the pools match the recipes. vms was listed when the
// image switch counter was gen: an image set after that may be missing from
// vms without having been deleted.
func (m *recipeManager) reconcile(ctx context.Context, recipes []*recipe.Recipe, bad map[string]error, vms []vm.Info, gen uint64) {
	have := map[string]vm.Info{}
	for _, v := range vms {
		have[v.Name] = v
	}
	taken := map[string]string{} // lowercase name and slug -> who has it
	for _, p := range m.static {
		who := "pool " + p.Name + " in the config file"
		taken[strings.ToLower(p.Name)] = who
		taken["slug:"+config.Slug(p.Name)] = who
		for _, l := range p.Labels {
			taken[strings.ToLower(l)] = "a label of " + who
		}
	}
	invalid := map[string]string{}
	for name, err := range bad {
		invalid[name] = err.Error()
	}
	var valid []*recipe.Recipe
	for _, r := range recipes {
		if who, ok := taken[r.Name]; ok {
			invalid[r.Name] = "the name is taken by " + who
			continue
		}
		if who, ok := taken["slug:"+config.Slug(r.Name)]; ok {
			invalid[r.Name] = "VM names would clash with " + who
			continue
		}
		if _, ok := m.cfg.Bases[r.Base]; !ok {
			invalid[r.Name] = fmt.Sprintf("base %q is not one of recipes.bases (%s)", r.Base, strings.Join(m.baseNames(), ", "))
			continue
		}
		taken[r.Name] = "recipe " + r.Name
		taken["slug:"+config.Slug(r.Name)] = "recipe " + r.Name
		valid = append(valid, r)
	}

	m.mu.Lock()
	for name, why := range invalid {
		if m.invalid[name] != why {
			m.log.Error("recipe is not used", "recipe", name, "reason", why)
		}
	}
	m.invalid = invalid
	seen := map[string]bool{}
	for name := range invalid {
		seen[name] = true // a broken recipe keeps its pool and image as they are
	}
	for _, r := range valid {
		seen[r.Name] = true
	}
	// Images of every recipe directory are kept, even without a pool (a
	// broken recipe after a restart, or a scale set that cannot be created
	// right now).
	m.seen = seen
	m.mu.Unlock()

	for _, r := range valid {
		baseImage := m.cfg.Bases[r.Base]
		want, wantErr := m.wantImage(r, baseImage, have)

		m.mu.Lock()
		e := m.entries[r.Name]
		m.mu.Unlock()
		if e == nil {
			if ctx.Err() != nil {
				return // shutting down: no new pools
			}
			// Serve an image built earlier right away (after a restart,
			// or while a newer one is built).
			image := ""
			if _, ok := have[want]; ok && want != "" {
				image = want
			} else {
				image = m.newestImage(r.Name, vms)
			}
			pc := m.poolConfig(r, image)
			id, err := m.deps.ensureSet(ctx, pc)
			if err != nil {
				m.log.Error("could not create the scale set for a recipe; will retry", "recipe", r.Name, "error", err)
				continue
			}
			if ctx.Err() != nil {
				return
			}
			e = &recipeEntry{setID: id}
			e.pool = m.deps.startPool(pc, id)
			m.mu.Lock()
			m.setImageLocked(e, image)
			if m.draining {
				e.pool.SetDraining(true)
			}
			m.entries[r.Name] = e
			m.mu.Unlock()
			m.log.Info("recipe pool added", "recipe", r.Name, "scale_set_id", id, "image", image)
		}

		m.mu.Lock()
		if e.removing {
			e.removing = false
			e.pool.SetDraining(m.draining)
			m.log.Info("recipe is back; pool kept", "recipe", r.Name)
		}
		e.recipe, e.baseImage = r, baseImage
		if wantErr != "" {
			// Keep the image name we had; build nothing until the base is
			// back.
			if wantErr != e.wantErr {
				m.log.Warn("cannot build recipe image now", "recipe", r.Name, "reason", wantErr)
			}
		} else {
			e.want = want
		}
		e.wantErr = wantErr
		if _, ok := have[e.image]; !ok && e.image != "" && e.imageGen <= gen {
			// Deleted by hand, say: build it again instead of failing
			// every runner.
			m.log.Warn("the image of a recipe pool is gone; it will be built again", "recipe", r.Name, "image", e.image)
			m.setImageLocked(e, "")
		}
		if _, ok := have[e.want]; ok && e.want != "" && e.want != e.image && e.building == "" {
			m.setImageLocked(e, e.want) // built before; nothing to do but use it
		}
		e.pool.Update(m.poolConfig(r, e.image))
		m.mu.Unlock()
	}

	var stop []*recipeEntry
	m.mu.Lock()
	for name, e := range m.entries {
		if seen[name] {
			continue
		}
		if !e.removing {
			e.removing = true
			e.pool.SetDraining(true)
			m.log.Info("recipe removed; its pool stops after its running jobs", "recipe", name)
		}
		if e.pool.ActiveVMs() == 0 && e.building == "" {
			stop = append(stop, e)
			delete(m.entries, name)
		}
	}
	m.mu.Unlock()
	for _, e := range stop {
		m.deps.stopPool(e.pool)
		// The scale set was made for the recipe; jobs that still ask for
		// it stay queued, as they would for any unknown label.
		if err := m.deps.deleteSet(ctx, e.setID); err != nil {
			m.log.Warn("could not delete the scale set of a removed recipe", "scale_set_id", e.setID, "error", err)
		}
		m.log.Info("recipe pool removed", "pool", e.pool.Snapshot().Name, "scale_set_id", e.setID)
	}
}

// wantImage names the image for the recipe's current inputs. While the
// base is missing or running (being rebuilt), it returns "" and a reason;
// the caller then keeps what it had.
func (m *recipeManager) wantImage(r *recipe.Recipe, baseImage string, have map[string]vm.Info) (string, string) {
	b, ok := have[baseImage]
	switch {
	case !ok:
		return "", fmt.Sprintf("base image %s not found", baseImage)
	case b.Running:
		return "", fmt.Sprintf("base image %s is running (being rebuilt?)", baseImage)
	case b.Source != "local":
		return "", fmt.Sprintf("base image %s must be a local VM", baseImage)
	}
	stamp, err := m.deps.stamp(baseImage)
	if err != nil {
		return "", err.Error()
	}
	return names.RecipeImage(m.host.VMNamePrefix, r.Name, recipe.ImageHash(r, baseImage, stamp, m.hashExtra...)), ""
}

func (m *recipeManager) recipeImages(name string, vms []vm.Info) []string {
	prefix := names.RecipeImagePrefix(m.host.VMNamePrefix, name)
	var out []string
	for _, v := range vms {
		if v.Source == "local" && strings.HasPrefix(v.Name, prefix) &&
			!strings.HasSuffix(v.Name, names.BuildSuffix) && !strings.HasSuffix(v.Name, names.VerifySuffix) {
			out = append(out, v.Name)
		}
	}
	sort.Strings(out)
	return out
}

// newestImage returns the recipe's most recently built image, or "".
func (m *recipeManager) newestImage(name string, vms []vm.Info) string {
	best, bestTime := "", time.Time{}
	for _, img := range m.recipeImages(name, vms) {
		t, err := m.deps.imageTime(img)
		if err != nil {
			continue
		}
		if best == "" || t.After(bestTime) {
			best, bestTime = img, t
		}
	}
	return best
}

func (m *recipeManager) baseNames() []string {
	out := make([]string, 0, len(m.cfg.Bases))
	for n := range m.cfg.Bases {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (m *recipeManager) poolConfig(r *recipe.Recipe, image string) config.Pool {
	pc := config.Pool{
		Name:           r.Name,
		Image:          image,
		CPU:            r.CPU,
		MemoryGB:       r.MemoryGB,
		MaxRunners:     m.host.MaxMacOSVMs,
		MaxJobDuration: config.Duration{Duration: 6 * time.Hour},
		HeadStart:      m.cfg.HeadStart[r.Name],
	}
	if r.MaxRunners > 0 && r.MaxRunners < pc.MaxRunners {
		pc.MaxRunners = r.MaxRunners
	}
	if r.MaxJobDuration > 0 {
		pc.MaxJobDuration.Duration = r.MaxJobDuration
	}
	return pc
}

// startBuild starts the next needed build, one at a time. Recipes whose
// pool has no image at all go first.
func (m *recipeManager) startBuild(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.draining || m.buildBusy || ctx.Err() != nil {
		return
	}
	now := m.now()
	var todo []string
	for name, e := range m.entries {
		if e.removing || e.want == "" || e.wantErr != "" || e.want == e.image || e.building != "" {
			continue
		}
		if e.failedWant == e.want && now.Before(e.retryAt) {
			continue
		}
		todo = append(todo, name)
	}
	if len(todo) == 0 {
		return
	}
	sort.Slice(todo, func(i, j int) bool {
		a, b := m.entries[todo[i]], m.entries[todo[j]]
		if (a.image == "") != (b.image == "") {
			return a.image == ""
		}
		return todo[i] < todo[j]
	})
	e := m.entries[todo[0]]
	timeout := m.cfg.MaxBuildTime.Duration
	if t := e.recipe.SetupTimeout; t > 0 && t < timeout {
		timeout = t
	}
	job := builder.Job{Recipe: e.recipe, BaseImage: e.baseImage, Image: e.want, SetupTimeout: timeout}
	bctx, cancel := context.WithCancel(ctx)
	job.Started = func() error { return m.buildStarted(bctx, job) }
	e.building, e.buildSince = e.want, now
	m.buildBusy, m.buildWaiting, m.buildCancel = true, true, cancel
	m.log.Info("building recipe image", "recipe", job.Recipe.Name, "image", job.Image, "base", job.BaseImage)
	m.buildWG.Add(1)
	go func() {
		defer m.buildWG.Done()
		defer cancel()
		res, err := m.deps.build(bctx, job)
		m.finishBuild(e, job, res, err)
		m.poke()
	}()
}

// buildStarted runs when a build got its slot. The build may have waited
// long: if tasuki is draining now, or the base changed meanwhile, the build
// is postponed and the next round decides again.
func (m *recipeManager) buildStarted(ctx context.Context, job builder.Job) error {
	m.mu.Lock()
	m.buildWaiting = false
	draining := m.draining
	m.mu.Unlock()
	if draining {
		return fmt.Errorf("%w: tasuki is draining", errPostponed)
	}
	vms, err := m.deps.list(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", errPostponed, err)
	}
	have := map[string]vm.Info{}
	for _, v := range vms {
		have[v.Name] = v
	}
	if want, why := m.wantImage(job.Recipe, job.BaseImage, have); want != job.Image {
		if why == "" {
			why = "the base image changed"
		}
		return fmt.Errorf("%w: %s", errPostponed, why)
	}
	return nil
}

func (m *recipeManager) finishBuild(e *recipeEntry, job builder.Job, res builder.Result, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.building = ""
	m.buildBusy, m.buildWaiting, m.buildCancel = false, false, nil
	e.lastLog = res.LogPath
	name := job.Recipe.Name
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, errPostponed) {
			m.log.Info("recipe image build postponed", "recipe", name, "image", job.Image, "reason", err)
			return
		}
		if e.failedWant != job.Image {
			e.failures = 0
		}
		e.failures++
		e.failedWant = job.Image
		wait := min(10*time.Minute<<min(e.failures-1, 10), 6*time.Hour)
		e.retryAt = m.now().Add(wait)
		e.lastErr = err.Error()
		m.log.Error("recipe image build failed", "recipe", name, "image", job.Image, "error", err,
			"log", res.LogPath, "retry_in", wait.String(), "output_tail", builder.Tail(res.LogPath, 15))
		return
	}
	e.failures, e.failedWant, e.lastErr = 0, "", ""
	e.lastBuilt = m.now()
	m.log.Info("recipe image built", "recipe", name, "image", job.Image, "took", res.Took.String(), "log", res.LogPath)
	if e.removing || e.want != job.Image {
		return // outdated already; collect deletes it
	}
	m.setImageLocked(e, job.Image)
	e.pool.Update(m.poolConfig(e.recipe, e.image))
}

// collect deletes recipe images (and build leftovers) nothing uses.
func (m *recipeManager) collect(ctx context.Context, vms []vm.Info) {
	m.mu.Lock()
	keep := map[string]bool{}
	for _, e := range m.entries {
		for _, n := range []string{e.image, e.building} {
			if n != "" {
				keep[n] = true
			}
		}
	}
	for name := range m.seen {
		if m.entries[name] == nil {
			if img := m.newestImage(name, vms); img != "" {
				keep[img] = true
			}
		}
	}
	now := m.now()
	var del []string
	present := map[string]bool{}
	for _, v := range vms {
		n := v.Name
		if v.Source != "local" || !names.IsRecipeImage(m.host.VMNamePrefix, n) {
			continue
		}
		present[n] = true
		if keep[n] || m.deps.building(n) {
			delete(m.unrefSince, n)
			continue
		}
		if strings.HasSuffix(n, names.BuildSuffix) || strings.HasSuffix(n, names.VerifySuffix) {
			del = append(del, n) // deleteVM stops it first if a crashed build left it running
			continue
		}
		if v.Running {
			continue // somebody is using it by hand
		}
		since, ok := m.unrefSince[n]
		if !ok {
			m.unrefSince[n] = now
			continue
		}
		if now.Sub(since) >= imageGrace {
			del = append(del, n)
		}
	}
	for n := range m.unrefSince {
		if !present[n] {
			delete(m.unrefSince, n)
		}
	}
	m.mu.Unlock()

	for _, n := range del {
		if err := m.deps.deleteVM(ctx, n); err != nil {
			m.log.Warn("could not delete unused recipe image", "vm", n, "error", err)
			continue
		}
		m.log.Info("deleted unused recipe image", "vm", n)
		m.mu.Lock()
		delete(m.unrefSince, n)
		m.mu.Unlock()
	}
}

// SetDraining stops (or resumes) builds and new VMs of recipe pools.
func (m *recipeManager) SetDraining(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.draining = on
	for _, e := range m.entries {
		e.pool.SetDraining(on || e.removing)
	}
	if on && m.buildWaiting && m.buildCancel != nil {
		m.buildCancel() // not started yet: start it after resume instead
	}
	if !on {
		m.poke()
	}
}

// Pools returns the recipe pools.
func (m *recipeManager) Pools() []recipePool {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.entries))
	for n := range m.entries {
		keys = append(keys, n)
	}
	sort.Strings(keys)
	out := make([]recipePool, len(keys))
	for i, n := range keys {
		out[i] = m.entries[n].pool
	}
	return out
}

// Has reports whether vmName is a runner VM of a recipe pool or a VM of a
// build in progress.
func (m *recipeManager) Has(vmName string) bool {
	if m.deps.building(vmName) {
		return true
	}
	for _, p := range m.Pools() {
		if p.Has(vmName) {
			return true
		}
	}
	return false
}

// Status reports the recipes for `tasuki status`.
func (m *recipeManager) Status() *control.RecipesStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := &control.RecipesStatus{
		Source:    m.cfg.GitURL,
		Revision:  m.rev,
		SyncError: m.syncErr,
		Recipes:   []control.RecipeStatus{},
		Invalid:   map[string]string{},
	}
	if st.Source == "" {
		st.Source = m.cfg.LocalDir
	}
	if !m.lastSync.IsZero() {
		t := m.lastSync
		st.LastSync = &t
	}
	for name, why := range m.invalid {
		if m.entries[name] == nil {
			st.Invalid[name] = why
		}
	}
	for name, e := range m.entries {
		rs := control.RecipeStatus{
			Name:      name,
			Image:     e.image,
			Want:      e.want,
			WantError: e.wantErr,
			Building:  e.building != "",
			Removing:  e.removing,
			Failures:  e.failures,
			LastError: e.lastErr,
			LastLog:   e.lastLog,
			Invalid:   m.invalid[name],
		}
		if e.recipe != nil {
			rs.Base = e.recipe.Base
		}
		if e.building != "" {
			t := e.buildSince
			rs.BuildingSince = &t
		}
		if e.failedWant != "" && e.failedWant == e.want {
			t := e.retryAt
			rs.RetryAt = &t
		}
		if !e.lastBuilt.IsZero() {
			t := e.lastBuilt
			rs.LastBuilt = &t
		}
		st.Recipes = append(st.Recipes, rs)
	}
	sort.Slice(st.Recipes, func(i, j int) bool { return st.Recipes[i].Name < st.Recipes[j].Name })
	return st
}

// Builds counts builds in progress (for `tasuki drain -wait`).
func (m *recipeManager) Builds() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range m.entries {
		if e.building != "" {
			n++
		}
	}
	return n
}
