package config

import (
	"strings"
	"testing"
	"time"
)

const sample = `
[github]
url = "https://github.com/example-org"
app_client_id = "Iv23example"
app_installation_id = 42
app_private_key_path = "/keys/app.pem"

[host]
ssh_private_key_path = "/keys/vm_ed25519"
keychain_password_path = "/keys/keychain-password"

[[pool]]
name = "macos-26-xcode-26.6"
image = "xcode-26.6"
cpu = 4
memory_gb = 8

  [[pool.dir]]
  name = "spm-cache"
  host_path = "/cache/spm"

[[pool]]
name = "macos-15-xcode-16.4"
image = "xcode-16.4"
max_runners = 1
max_job_duration = "2h"
`

func TestParseDefaults(t *testing.T) {
	c, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	h := c.Host
	if h.MaxMacOSVMs != 2 || h.VMNamePrefix != "tasuki" || h.SSHUser != "admin" || h.MinFreeDiskGB != 60 {
		t.Errorf("host defaults: %+v", h)
	}
	if h.KeychainPath == "" || !strings.HasSuffix(h.KeychainPath, "Library/Keychains/login.keychain-db") {
		t.Errorf("keychain path default: %q", h.KeychainPath)
	}
	if h.IdleTimeout.Duration != 10*time.Minute || h.BootTimeout.Duration != 5*time.Minute {
		t.Errorf("timeouts: %+v", h)
	}
	if !h.ShouldSetHostname() {
		t.Error("set_hostname should default to true")
	}
	p0, p1 := c.Pools[0], c.Pools[1]
	if p0.MaxRunners != 2 || p0.MaxJobDuration.Duration != 6*time.Hour {
		t.Errorf("pool 0 defaults: %+v", p0)
	}
	if !p0.Dirs[0].IsReadOnly() {
		t.Error("dirs should default to read-only")
	}
	if p1.MaxRunners != 1 || p1.MaxJobDuration.Duration != 2*time.Hour {
		t.Errorf("pool 1: %+v", p1)
	}
	if c.GitHub.RunnerGroup != "default" {
		t.Errorf("runner group: %q", c.GitHub.RunnerGroup)
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name, edit, want string
	}{
		{"unknown key", `max_macos_vms = 2`, "max_macos_vm"},
		{"too many VMs", `max_macos_vms = 3`, "max_macos_vms must be between 1 and 2"},
		{"image looks like a runner VM", `image = "tasuki-something"`, "must not start with"},
		{"bad pool name", `name = "has space"`, "name must be"},
		{"bad runner dir", `runner_dir = "~/a b"`, "runner_dir"},
		{"bad duration", `idle_timeout = "soon"`, "idle_timeout"},
		{"max runners above host", `max_runners = 3`, "max_runners must be between"},
		{"negative head start", `head_start = "-1m"`, "head_start must be between 0 and 2h"},
		{"head start too long", `head_start = "2h1m"`, "head_start must be between 0 and 2h"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var src string
			switch tc.name {
			case "unknown key":
				src = strings.Replace(sample, "[host]", "[host]\nmax_macos_vm = 2", 1)
			case "too many VMs", "bad runner dir", "bad duration":
				src = strings.Replace(sample, "[host]", "[host]\n"+tc.edit, 1)
			case "image looks like a runner VM":
				src = strings.Replace(sample, `image = "xcode-26.6"`, tc.edit, 1)
			case "bad pool name":
				src = strings.Replace(sample, `name = "macos-26-xcode-26.6"`, tc.edit, 1)
			case "max runners above host", "negative head start", "head start too long":
				src = strings.Replace(sample, "max_runners = 1", tc.edit, 1)
			}
			_, err := Parse([]byte(src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestDuplicateSlug(t *testing.T) {
	src := strings.Replace(sample, `name = "macos-15-xcode-16.4"`, `name = "macos-26-xcode-26-6"`, 1)
	if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "clash") {
		t.Fatalf("got %v", err)
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"macos-26-xcode-26.6": "macos-26-xcode-26-6",
		"Mac_OS..15":          "mac-os-15",
		"x":                   "x",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExampleConfigParses(t *testing.T) {
	if _, err := Load("../../examples/config.toml"); err != nil {
		t.Fatal(err)
	}
}

func TestStandbysMustLeaveASlot(t *testing.T) {
	src := strings.Replace(sample, "cpu = 4", "cpu = 4\nmin_idle = 2", 1)
	if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "min_idle add up") {
		t.Fatalf("got %v", err)
	}
	src = strings.Replace(sample, "cpu = 4", "cpu = 4\nmin_idle = 1", 1)
	if _, err := Parse([]byte(src)); err != nil {
		t.Fatalf("one standby with two pools should be fine: %v", err)
	}
}

const recipesOnly = `
[github]
url = "https://github.com/example-org"
app_client_id = "Iv23example"
app_installation_id = 42
app_private_key_path = "/keys/app.pem"

[host]
ssh_private_key_path = "/keys/vm_ed25519"
log_file = "/logs/tasuki/tasuki.log"

[recipes]
git_url = "git@github.com:example-org/ci-images.git"
git_ssh_key_path = "/keys/recipes"

[recipes.bases]
"xcode-26.6" = "xcode-26.6-2027-01"
`

func TestRecipes(t *testing.T) {
	c, err := Parse([]byte(recipesOnly))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Recipes
	if r == nil || r.GitBranch != "main" || r.Subdir != "recipes" || r.LogDir != "/logs/tasuki/builds" ||
		r.PollInterval.Duration != 2*time.Minute || r.MaxBuildTime.Duration != time.Hour {
		t.Fatalf("recipes defaults: %+v", r)
	}
	if r.Bases["xcode-26.6"] != "xcode-26.6-2027-01" {
		t.Errorf("bases: %v", r.Bases)
	}

	for _, tc := range []struct{ from, to, want string }{
		{`git_url = "git@github.com:example-org/ci-images.git"`, `local_dir = "relative"`, "local_dir must be an absolute path"},
		{`git_ssh_key_path = "/keys/recipes"`, `local_dir = "/srv/recipes"`, "only one of git_url and local_dir"},
		{`"xcode-26.6" = "xcode-26.6-2027-01"`, `"xcode-26.6" = "tasuki-x"`, "must not start with"},
		{`[recipes.bases]
"xcode-26.6" = "xcode-26.6-2027-01"`, ``, "at least one base image"},
		{`git_ssh_key_path = "/keys/recipes"`, `subdir = "../elsewhere"`, "subdir"},
		{`git_ssh_key_path = "/keys/recipes"`, `git_branch = "-x"`, "git_branch"},
		{`git_ssh_key_path = "/keys/recipes"`, `poll_interval = "1s"`, "poll_interval"},
	} {
		src := strings.Replace(recipesOnly, tc.from, tc.to, 1)
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q -> %q: got %v, want %q", tc.from, tc.to, err, tc.want)
		}
	}

	noPools := recipesOnly[:strings.Index(recipesOnly, "[recipes]")]
	if _, err := Parse([]byte(noPools)); err == nil || !strings.Contains(err.Error(), "at least one [[pool]]") {
		t.Errorf("a config without pools and recipes: got %v", err)
	}
}

func TestHeadStart(t *testing.T) {
	c, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range c.Pools {
		if p.HeadStart.Duration != 0 {
			t.Errorf("pool %s has a head start of %s without asking for one", p.Name, p.HeadStart)
		}
	}
	c, err = Parse([]byte(strings.Replace(sample, "max_runners = 1", `head_start = "15m"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if a, b := c.Pools[0].HeadStart.Duration, c.Pools[1].HeadStart.Duration; a != 0 || b != 15*time.Minute {
		t.Errorf("head starts %s and %s, want 0 and 15m", a, b)
	}

	if c, err = Parse([]byte(recipesOnly)); err != nil || len(c.Recipes.HeadStart) != 0 {
		t.Fatalf("recipes without head starts: %v, %v", c.Recipes.HeadStart, err)
	}
	c, err = Parse([]byte(recipesOnly + "\n[recipes.head_start]\n\"app-foo\" = \"15m\"\n\"app-bar\" = \"0s\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if h := c.Recipes.HeadStart; len(h) != 2 || h["app-foo"].Duration != 15*time.Minute || h["app-bar"].Duration != 0 {
		t.Errorf("recipes' head starts: %v", h)
	}
	pool := "\n[[pool]]\nname = \"p\"\nimage = \"xcode-26.6\"\n"
	for _, tc := range []struct{ add, want string }{
		{"\"app-foo\" = \"-1s\"", "recipes.head_start.app-foo must be between 0 and 2h"},
		{"\"app-foo\" = \"3h\"", "recipes.head_start.app-foo must be between 0 and 2h"},
		{"\"app-foo\" = \"soon\"", "soon"},
		{"\"app foo\" = \"15m\"", "is not valid"},
		{"\"p\" = \"15m\"" + pool, "is a [[pool]]"},
	} {
		if _, err := Parse([]byte(recipesOnly + "\n[recipes.head_start]\n" + tc.add + "\n")); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.add, err, tc.want)
		}
	}
}

func TestStandbysLeaveASlotForRecipes(t *testing.T) {
	src := strings.Replace(recipesOnly, "[recipes]", `[[pool]]
name = "p"
image = "xcode-26.6"
min_idle = 2

[recipes]`, 1)
	if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "min_idle add up") {
		t.Fatalf("got %v", err)
	}
}
