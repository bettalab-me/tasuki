package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bettalab-me/tasuki/internal/config"
	"github.com/bettalab-me/tasuki/internal/control"
	"github.com/bettalab-me/tasuki/internal/daemon"
	"github.com/bettalab-me/tasuki/internal/ghapi"
	"github.com/bettalab-me/tasuki/internal/gitsync"
	"github.com/bettalab-me/tasuki/internal/guest"
	"github.com/bettalab-me/tasuki/internal/keychain"
	"github.com/bettalab-me/tasuki/internal/recipe"
	"github.com/bettalab-me/tasuki/internal/reconcile"
	"github.com/bettalab-me/tasuki/internal/vm"
)

func controlClient(path string) (*control.Client, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	return control.NewClient(cfg.Host.StateDir), nil
}

func cmdStatus(args []string) error {
	fs, path := newFlags("status")
	asJSON := fs.Bool("json", false, "print JSON")
	_ = fs.Parse(args)
	c, err := controlClient(*path)
	if err != nil {
		return err
	}
	st, err := c.Status(context.Background())
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	printStatus(st)
	return nil
}

func printStatus(st *control.Status) {
	now := st.GeneratedAt
	yesNo := map[bool]string{true: "yes", false: "no"}
	fmt.Printf("tasuki %s (pid %d), up %s, draining: %s\n", st.Version, st.PID, age(now, st.StartedAt), yesNo[st.Draining])
	fmt.Printf("slots: %d of %d in use", len(st.Scheduler.Held), st.Scheduler.Max)
	if st.Scheduler.Foreign > 0 {
		fmt.Printf(", %d taken by other VMs", st.Scheduler.Foreign)
	}
	fmt.Printf(", %d waiting; disk: %d GB free (minimum %d GB)\n", len(st.Scheduler.Waiting), st.DiskFreeGB, st.MinFreeGB)
	for _, h := range st.Holds {
		fmt.Printf("held for %q: slot %d, for %s\n", h.Name, h.Slot, age(now, h.Since))
	}
	for _, wt := range st.Scheduler.Waiting {
		if name, ok := strings.CutPrefix(wt.Owner, "hold:"); ok {
			fmt.Printf("waiting to hold for %q: %s (ahead of jobs)\n", name, age(now, wt.Since))
		}
	}
	fmt.Println()

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	var errs []string
	fmt.Fprintln(w, "POOL / VM\tSTATE\tFOR\tSLOT\tJOB")
	for _, p := range st.Pools {
		state := "listening"
		switch {
		case !p.Listening:
			state = "reconnecting"
		case p.BackoffUntil != nil:
			state = "backoff until " + p.BackoffUntil.Local().Format("15:04:05")
		}
		if p.Image == "" {
			state += ", no image yet"
		}
		if p.Draining {
			state += ", draining"
		}
		if p.HeadStart != "" {
			state += ", head start " + p.HeadStart
		}
		jobs := ""
		if s := p.Statistics; s != nil {
			jobs = fmt.Sprintf("jobs: %d assigned, %d running", s.TotalAssignedJobs, s.TotalRunningJobs)
		}
		fmt.Fprintf(w, "%s\t%s\t\t\t%s\n", p.Name, state, jobs)
		for _, r := range p.Runners {
			slot := "-"
			if r.Slot != nil {
				slot = fmt.Sprint(*r.Slot)
			}
			job := r.Job
			if r.Repo != "" {
				job = r.Repo + ": " + job
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", r.Name, r.State, age(now, r.Since), slot, job)
		}
		// Recent errors only: a reconnect that worked long ago is noise.
		if p.LastError != "" && p.LastErrorAt != nil && now.Sub(*p.LastErrorAt) < 15*time.Minute {
			errs = append(errs, fmt.Sprintf("%s (%s ago): %s", p.Name, age(now, *p.LastErrorAt), truncate(p.LastError, 200)))
		}
	}
	w.Flush()
	if r := st.Recipes; r != nil {
		printRecipes(now, r)
	}
	if len(errs) > 0 {
		fmt.Println("\nrecent errors:")
		for _, e := range errs {
			fmt.Println("  " + e)
		}
	}
}

func printRecipes(now time.Time, r *control.RecipesStatus) {
	fmt.Printf("\nrecipes from %s", r.Source)
	if r.Revision != "" {
		fmt.Printf(" at %.12s", r.Revision)
	}
	if r.LastSync != nil {
		fmt.Printf(" (updated %s ago)", age(now, *r.LastSync))
	}
	fmt.Println()
	if r.SyncError != "" {
		fmt.Printf("  cannot update: %s\n", truncate(r.SyncError, 300))
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "RECIPE\tBASE\tSTATE\tIMAGE")
	for _, rs := range r.Recipes {
		state := "ready"
		switch {
		case rs.Removing:
			state = "removing"
		case rs.Building && rs.BuildingSince != nil:
			state = "building for " + age(now, *rs.BuildingSince)
		case rs.RetryAt != nil:
			state = "failed, retry at " + rs.RetryAt.Local().Format("15:04")
		case rs.WantError != "":
			state = "waiting: " + rs.WantError
		case rs.Image == "":
			state = "no image yet"
		case rs.Want != "" && rs.Want != rs.Image:
			state = "update pending"
		}
		image := rs.Image
		if image == "" {
			image = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", rs.Name, rs.Base, state, image)
	}
	w.Flush()
	for _, rs := range r.Recipes {
		if rs.LastError != "" && rs.RetryAt != nil {
			fmt.Printf("  %s: last build failed: %s\n    log: %s\n", rs.Name, truncate(rs.LastError, 200), rs.LastLog)
		}
		if rs.Invalid != "" {
			fmt.Printf("  %s: the recipe is broken now (the last good version is used): %s\n", rs.Name, truncate(rs.Invalid, 200))
		}
	}
	names := make([]string, 0, len(r.Invalid))
	for n := range r.Invalid {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Printf("  %s: not used: %s\n", n, truncate(r.Invalid[n], 200))
	}
}

func age(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func cmdDrain(args []string) error {
	fs, path := newFlags("drain")
	wait := fs.Bool("wait", false, "wait until no runner VM is left")
	_ = fs.Parse(args)
	c, err := controlClient(*path)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := c.Drain(ctx)
	if err != nil {
		return err
	}
	fmt.Println("draining: no new VMs will be started; running jobs finish. Undo with `tasuki resume`.")
	for *wait {
		n := st.Builds
		for _, p := range st.Pools {
			n += len(p.Runners)
		}
		if n == 0 {
			fmt.Println("no runner VMs or image builds left")
			return nil
		}
		fmt.Printf("%s  %d runner VM(s) or image build(s) left\n", time.Now().Format("15:04:05"), n)
		time.Sleep(10 * time.Second)
		if st, err = c.Status(ctx); err != nil {
			return err
		}
	}
	return nil
}

func cmdResume(args []string) error {
	fs, path := newFlags("resume")
	_ = fs.Parse(args)
	c, err := controlClient(*path)
	if err != nil {
		return err
	}
	if _, err := c.Resume(context.Background()); err != nil {
		return err
	}
	fmt.Println("resumed: VMs are started for jobs again")
	return nil
}

func cmdCleanup(args []string) error {
	fs, path := newFlags("cleanup")
	_ = fs.Parse(args)
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	h := cfg.Host
	lock, err := daemon.Lock(h.StateDir)
	if err != nil {
		return fmt.Errorf("%w; tasuki cleans up by itself when it starts", err)
	}
	defer lock.Close()

	tartPath, err := vm.FindTart(h.TartPath)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var lookup reconcile.RunnerLookup
	var janitor *reconcile.Janitor
	if client, err := ghapi.NewClient(cfg.GitHub, version, slog.New(slog.DiscardHandler)); err != nil {
		log.Warn("not removing runner registrations on GitHub", "error", err)
	} else {
		lookup, janitor = client, reconcile.NewJanitor(client, log)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	removed, err := reconcile.Cleanup(ctx, vm.NewTart(tartPath), lookup, janitor, h.VMNamePrefix, log)
	fmt.Printf("removed %d leftover VM(s)\n", len(removed))
	if janitor != nil && janitor.Pending() > 0 {
		fmt.Printf("%d runner registration(s) still have a running job on GitHub; tasuki retries removing them when it runs, and GitHub drops them within a day\n", janitor.Pending())
	}
	return err
}

// cmdCheck checks everything tasuki needs, without changing anything.
func cmdCheck(args []string) error {
	fs, path := newFlags("check")
	_ = fs.Parse(args)
	failed := false
	ok := func(f string, a ...any) { fmt.Printf("ok    "+f+"\n", a...) }
	warn := func(f string, a ...any) { fmt.Printf("warn  "+f+"\n", a...) }
	fail := func(f string, a ...any) { fmt.Printf("FAIL  "+f+"\n", a...); failed = true }

	cfg, err := config.Load(*path)
	if err != nil {
		fail("config: %v", err)
		return exitCode(1)
	}
	h := cfg.Host
	ok("config %s (%d pool(s), up to %d VMs at once)", cfg.Path, len(cfg.Pools), h.MaxMacOSVMs)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := ghapi.CheckKeyFile(cfg.GitHub.AppPrivateKeyPath); err != nil {
		fail("GitHub App key: %v", err)
	} else {
		ok("GitHub App key %s", cfg.GitHub.AppPrivateKeyPath)
	}
	if err := ghapi.CheckKeyFile(h.SSHPrivateKeyPath); err != nil {
		fail("SSH key: %v", err)
	} else if _, err := guest.NewDialer(h.SSHPrivateKeyPath, h.SSHUser); err != nil {
		fail("SSH key: %v", err)
	} else {
		ok("SSH key %s (user %s)", h.SSHPrivateKeyPath, h.SSHUser)
	}
	if h.KeychainPasswordPath != "" {
		if err := keychain.Unlock(ctx, h.KeychainPath, h.KeychainPasswordPath); err != nil {
			fail("keychain: %v", err)
		} else {
			ok("login keychain unlocked (%s)", h.KeychainPath)
		}
	} else {
		warn("host.keychain_password_path is not set: VMs only start if the login keychain is already unlocked")
	}

	var driver *vm.Tart
	if tartPath, err := vm.FindTart(h.TartPath); err != nil {
		fail("tart: %v", err)
	} else {
		driver = vm.NewTart(tartPath)
		if v, err := driver.Version(ctx); err != nil {
			fail("tart: %v", err)
		} else {
			ok("tart %s (%s)", v, tartPath)
		}
	}
	if driver != nil {
		if vms, err := driver.List(ctx); err != nil {
			fail("tart list: %v", err)
		} else {
			have := map[string]bool{}
			for _, v := range vms {
				have[v.Name] = true
			}
			for _, p := range cfg.Pools {
				if have[p.Image] {
					ok("pool %s: image %s", p.Name, p.Image)
				} else {
					fail("pool %s: image %s not found in `tart list`", p.Name, p.Image)
				}
				for _, d := range p.Dirs {
					if st, err := os.Stat(d.HostPath); err != nil || !st.IsDir() {
						fail("pool %s: dir %s: %s is not a directory", p.Name, d.Name, d.HostPath)
					}
				}
			}
			if r := cfg.Recipes; r != nil {
				bases := make([]string, 0, len(r.Bases))
				for b := range r.Bases {
					bases = append(bases, b)
				}
				sort.Strings(bases)
				for _, b := range bases {
					if img := r.Bases[b]; have[img] {
						ok("recipe base %s: image %s", b, img)
					} else {
						fail("recipe base %s: image %s not found in `tart list`", b, img)
					}
				}
			}
			if left, err := reconcile.Leftovers(ctx, driver, h.VMNamePrefix); err == nil && len(left) > 0 {
				n := make([]string, len(left))
				for i, v := range left {
					n[i] = v.Name
				}
				warn("runner VMs exist: %s", strings.Join(n, ", "))
			}
		}
	}
	if r := cfg.Recipes; r != nil {
		checkRecipes(ctx, cfg, ok, warn, fail)
	}
	if free, err := vm.FreeBytes(); err != nil {
		fail("disk: %v", err)
	} else if gb := int(free >> 30); gb < h.MinFreeDiskGB {
		fail("disk: %d GB free, below host.min_free_disk_gb (%d GB): no VMs will start", gb, h.MinFreeDiskGB)
	} else {
		ok("disk: %d GB free (minimum %d GB)", gb, h.MinFreeDiskGB)
	}

	if client, err := ghapi.NewClient(cfg.GitHub, version, slog.New(slog.DiscardHandler)); err != nil {
		fail("GitHub client: %v", err)
	} else if groupID, err := ghapi.RunnerGroupID(ctx, client, cfg.GitHub.RunnerGroup); err != nil {
		fail("GitHub: %v", err)
	} else {
		ok("GitHub: %s, runner group %q (id %d)", cfg.GitHub.URL, cfg.GitHub.RunnerGroup, groupID)
		for _, p := range cfg.Pools {
			set, err := client.GetRunnerScaleSet(ctx, groupID, p.Name)
			switch {
			case err != nil:
				fail("pool %s: scale set: %v", p.Name, err)
			case set == nil:
				warn("pool %s: scale set does not exist yet (created when tasuki starts)", p.Name)
			default:
				ok("pool %s: scale set id %d", p.Name, set.ID)
			}
		}
	}

	st, err := control.NewClient(h.StateDir).Status(ctx)
	switch {
	case errors.Is(err, control.ErrNotRunning):
		warn("tasuki is not running")
	case err != nil:
		fail("control socket: %v", err)
	default:
		ok("tasuki %s is running (pid %d), %d runner VM(s)", st.Version, st.PID, st.RunningVMs)
	}

	if failed {
		return exitCode(1)
	}
	return nil
}

func checkRecipes(ctx context.Context, cfg *config.Config, ok, warn, fail func(string, ...any)) {
	r, h := cfg.Recipes, cfg.Host
	dir := r.LocalDir
	if r.GitURL != "" {
		if r.GitSSHKeyPath != "" {
			if err := ghapi.CheckKeyFile(r.GitSSHKeyPath); err != nil {
				fail("recipes: git key: %v", err)
				return
			}
		}
		repo := &gitsync.Repo{URL: r.GitURL, Branch: r.GitBranch, SSHKeyPath: r.GitSSHKeyPath,
			KnownHostsPath: filepath.Join(h.StateDir, "known_hosts")}
		if commit, err := repo.RemoteHead(ctx); err != nil {
			fail("recipes: cannot read %s: %v", r.GitURL, err)
		} else {
			ok("recipes: %s branch %s is at %.12s", r.GitURL, r.GitBranch, commit)
		}
		dir = filepath.Join(h.StateDir, "recipes-checkout")
	}
	recipes, bad, err := recipe.Scan(filepath.Join(dir, r.Subdir))
	switch {
	case errors.Is(err, os.ErrNotExist) && r.GitURL != "":
		warn("recipes: no checkout yet (tasuki fetches the recipes when it runs)")
		return
	case err != nil:
		fail("recipes: %v", err)
		return
	}
	names := make([]string, len(recipes))
	for i, rc := range recipes {
		names[i] = rc.Name
		if _, known := r.Bases[rc.Base]; !known {
			fail("recipe %s: base %q is not one of recipes.bases", rc.Name, rc.Base)
		}
	}
	ok("recipes in %s: %d (%s)", filepath.Join(dir, r.Subdir), len(recipes), strings.Join(names, ", "))
	badNames := make([]string, 0, len(bad))
	for n := range bad {
		badNames = append(badNames, n)
	}
	sort.Strings(badNames)
	for _, n := range badNames {
		warn("recipe %s is not valid: %v", n, bad[n])
	}
	ahead := make([]string, 0, len(r.HeadStart))
	for n := range r.HeadStart {
		ahead = append(ahead, n)
	}
	sort.Strings(ahead)
	for _, n := range ahead {
		if _, broken := bad[n]; broken || slices.Contains(names, n) {
			ok("recipe %s: head start %s", n, r.HeadStart[n].Duration)
		} else {
			warn("recipes.head_start.%s: there is no such recipe (yet)", n)
		}
	}
}
