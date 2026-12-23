// Package config loads and validates tasuki's TOML configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// MaxMacOSVMs is the most macOS guests Virtualization.framework runs at once
// on one host (Apple's license allows two additional macOS instances).
const MaxMacOSVMs = 2

// MaxHeadStart is the longest head_start. It is also how long a pool's
// requests can make another pool's request wait behind them, so it is short.
const MaxHeadStart = 2 * time.Hour

// Config is the whole configuration file.
type Config struct {
	GitHub  GitHub   `toml:"github"`
	Host    Host     `toml:"host"`
	Pools   []Pool   `toml:"pool"`
	Recipes *Recipes `toml:"recipes"`

	// Path is the file the configuration was read from.
	Path string `toml:"-"`
}

// GitHub holds where and how tasuki registers its scale sets.
type GitHub struct {
	URL               string `toml:"url"`
	RunnerGroup       string `toml:"runner_group"`
	AppClientID       string `toml:"app_client_id"`
	AppInstallationID int64  `toml:"app_installation_id"`
	AppPrivateKeyPath string `toml:"app_private_key_path"`
}

// Host holds settings shared by every pool on this machine.
type Host struct {
	MaxMacOSVMs          int    `toml:"max_macos_vms"`
	VMNamePrefix         string `toml:"vm_name_prefix"`
	MinFreeDiskGB        int    `toml:"min_free_disk_gb"`
	TartPath             string `toml:"tart_path"`
	SSHPrivateKeyPath    string `toml:"ssh_private_key_path"`
	SSHUser              string `toml:"ssh_user"`
	RunnerDir            string `toml:"runner_dir"`
	SetHostname          *bool  `toml:"set_hostname"`
	KeychainPath         string `toml:"keychain_path"`
	KeychainPasswordPath string `toml:"keychain_password_path"`
	StateDir             string `toml:"state_dir"`
	LogFormat            string `toml:"log_format"`
	LogLevel             string `toml:"log_level"`
	LogFile              string `toml:"log_file"`
	LogMaxSizeMB         int    `toml:"log_max_size_mb"`
	LogKeep              int    `toml:"log_keep"`

	CloneTimeout       Duration `toml:"clone_timeout"`
	BootTimeout        Duration `toml:"boot_timeout"`
	RunnerStartTimeout Duration `toml:"runner_start_timeout"`
	IdleTimeout        Duration `toml:"idle_timeout"`
	TeardownTimeout    Duration `toml:"teardown_timeout"`
}

// Pool is one VM image served through one scale set.
type Pool struct {
	Name           string   `toml:"name"`
	Labels         []string `toml:"labels"`
	Image          string   `toml:"image"`
	CPU            int      `toml:"cpu"`
	MemoryGB       int      `toml:"memory_gb"`
	MaxRunners     int      `toml:"max_runners"`
	MinIdle        int      `toml:"min_idle"`
	MaxJobDuration Duration `toml:"max_job_duration"`
	HeadStart      Duration `toml:"head_start"` // queue for a slot as if having asked this much earlier
	Dirs           []Dir    `toml:"dir"`
}

// Recipes turns image recipes into pools. Each directory <subdir>/<name>/
// with a recipe.toml and a setup.sh becomes the pool <name>, served from an
// image tasuki builds by running setup.sh on one of the base images. The
// recipes come from a Git repository (git_url) or a local directory
// (local_dir).
type Recipes struct {
	GitURL        string            `toml:"git_url"`
	GitBranch     string            `toml:"git_branch"`
	GitSSHKeyPath string            `toml:"git_ssh_key_path"`
	LocalDir      string            `toml:"local_dir"`
	Subdir        string            `toml:"subdir"`
	PollInterval  Duration          `toml:"poll_interval"`
	MaxBuildTime  Duration          `toml:"max_build_time"`
	LogDir        string            `toml:"log_dir"`
	Bases         map[string]string `toml:"bases"` // name recipes use -> local Tart VM

	// HeadStart is the head_start of recipes' pools, by recipe name. It is
	// here and not in recipe.toml, so that who may write recipes cannot put
	// their own jobs first.
	HeadStart map[string]Duration `toml:"head_start"`
}

// Dir is a host directory shared into the VM (mounted by macOS guests under
// "/Volumes/My Shared Files/<name>").
type Dir struct {
	Name     string `toml:"name"`
	HostPath string `toml:"host_path"`
	ReadOnly *bool  `toml:"read_only"`
}

// IsReadOnly reports whether the directory is shared read-only (the default).
func (d Dir) IsReadOnly() bool { return d.ReadOnly == nil || *d.ReadOnly }

// ShouldSetHostname reports whether VMs are renamed after their VM name.
func (h Host) ShouldSetHostname() bool { return h.SetHostname == nil || *h.SetHostname }

// Duration is a time.Duration written as a Go duration string ("90s", "6h").
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// DefaultPath returns $TASUKI_CONFIG, or ~/.config/tasuki/config.toml.
func DefaultPath() string {
	if p := os.Getenv("TASUKI_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "config.toml"
	}
	return filepath.Join(home, ".config", "tasuki", "config.toml")
}

// Load reads, defaults and validates the file at path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Path = path
	return c, nil
}

// Parse decodes TOML, applies defaults, expands "~/" paths and validates.
// Unknown keys are errors, so typos do not silently fall back to defaults.
func Parse(b []byte) (*Config, error) {
	var c Config
	md, err := toml.Decode(string(b), &c)
	if err != nil {
		return nil, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	if err := c.applyDefaults(); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() error {
	g := &c.GitHub
	if g.RunnerGroup == "" {
		g.RunnerGroup = "default"
	}
	h := &c.Host
	if h.MaxMacOSVMs == 0 {
		h.MaxMacOSVMs = MaxMacOSVMs
	}
	if h.VMNamePrefix == "" {
		h.VMNamePrefix = "tasuki"
	}
	if h.MinFreeDiskGB == 0 {
		h.MinFreeDiskGB = 60
	}
	if h.SSHUser == "" {
		h.SSHUser = "admin"
	}
	if h.RunnerDir == "" {
		h.RunnerDir = "~/actions-runner"
	}
	if h.KeychainPath == "" && h.KeychainPasswordPath != "" {
		h.KeychainPath = "~/Library/Keychains/login.keychain-db"
	}
	if h.StateDir == "" {
		h.StateDir = "~/.local/state/tasuki"
	}
	if h.LogFormat == "" {
		h.LogFormat = "json"
	}
	if h.LogLevel == "" {
		h.LogLevel = "info"
	}
	if h.LogMaxSizeMB == 0 {
		h.LogMaxSizeMB = 10
	}
	if h.LogKeep == 0 {
		h.LogKeep = 5
	}
	defDur(&h.CloneTimeout, 5*time.Minute)
	defDur(&h.BootTimeout, 5*time.Minute)
	defDur(&h.RunnerStartTimeout, 3*time.Minute)
	defDur(&h.IdleTimeout, 10*time.Minute)
	defDur(&h.TeardownTimeout, 2*time.Minute)

	if r := c.Recipes; r != nil {
		if r.GitURL != "" && r.GitBranch == "" {
			r.GitBranch = "main"
		}
		if r.Subdir == "" {
			r.Subdir = "recipes"
		}
		defDur(&r.PollInterval, 2*time.Minute)
		defDur(&r.MaxBuildTime, time.Hour)
		if r.LogDir == "" {
			if h.LogFile != "" {
				r.LogDir = filepath.Join(filepath.Dir(h.LogFile), "builds")
			} else {
				r.LogDir = filepath.Join(h.StateDir, "builds")
			}
		}
	}

	for i := range c.Pools {
		p := &c.Pools[i]
		if p.MaxRunners == 0 {
			p.MaxRunners = h.MaxMacOSVMs
		}
		defDur(&p.MaxJobDuration, 6*time.Hour)
	}

	// Expand "~/" in host paths. (runner_dir is a guest path: left alone.)
	var err error
	for _, s := range []*string{&g.AppPrivateKeyPath, &h.TartPath, &h.SSHPrivateKeyPath,
		&h.KeychainPath, &h.KeychainPasswordPath, &h.StateDir, &h.LogFile} {
		if *s, err = ExpandHome(*s); err != nil {
			return err
		}
	}
	if r := c.Recipes; r != nil {
		for _, s := range []*string{&r.GitSSHKeyPath, &r.LocalDir, &r.LogDir} {
			if *s, err = ExpandHome(*s); err != nil {
				return err
			}
		}
	}
	for i := range c.Pools {
		for j := range c.Pools[i].Dirs {
			d := &c.Pools[i].Dirs[j]
			if d.HostPath, err = ExpandHome(d.HostPath); err != nil {
				return err
			}
		}
	}
	return nil
}

func defDur(d *Duration, v time.Duration) {
	if d.Duration == 0 {
		d.Duration = v
	}
}

// ExpandHome replaces a leading "~/" with the current user's home directory.
func ExpandHome(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
	}
	return p, nil
}

var (
	prefixRe    = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)
	poolNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	dirNameRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	sshUserRe   = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	runnerDirRe = regexp.MustCompile(`^[A-Za-z0-9_./~-]+$`)
	branchRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
)

// Validate checks the (defaulted) configuration.
func (c *Config) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	g := c.GitHub
	if !strings.HasPrefix(g.URL, "https://") {
		bad("github.url must be an https:// URL of an organization or repository")
	}
	if g.AppClientID == "" {
		bad("github.app_client_id is required")
	}
	if g.AppInstallationID <= 0 {
		bad("github.app_installation_id is required")
	}
	if g.AppPrivateKeyPath == "" {
		bad("github.app_private_key_path is required")
	}

	h := c.Host
	if h.MaxMacOSVMs < 1 || h.MaxMacOSVMs > MaxMacOSVMs {
		bad("host.max_macos_vms must be between 1 and %d", MaxMacOSVMs)
	}
	if !prefixRe.MatchString(h.VMNamePrefix) {
		bad("host.vm_name_prefix must be 1-16 lowercase letters or digits, starting with a letter")
	}
	if h.MinFreeDiskGB < 0 {
		bad("host.min_free_disk_gb must not be negative")
	}
	if h.SSHPrivateKeyPath == "" {
		bad("host.ssh_private_key_path is required")
	}
	if !sshUserRe.MatchString(h.SSHUser) {
		bad("host.ssh_user %q is not a valid user name", h.SSHUser)
	}
	if !runnerDirRe.MatchString(h.RunnerDir) {
		bad("host.runner_dir %q may only contain letters, digits and _ . / ~ -", h.RunnerDir)
	}
	if h.KeychainPasswordPath == "" && c.Host.KeychainPath != "" {
		bad("host.keychain_path needs host.keychain_password_path")
	}
	if h.LogFormat != "json" && h.LogFormat != "text" {
		bad("host.log_format must be \"json\" or \"text\"")
	}
	if h.LogFile != "" && !filepath.IsAbs(h.LogFile) {
		bad("host.log_file must be an absolute path (or start with ~/)")
	}
	if h.LogMaxSizeMB < 1 || h.LogKeep < 0 {
		bad("host.log_max_size_mb must be at least 1 and host.log_keep not negative")
	}
	switch h.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		bad("host.log_level must be debug, info, warn or error")
	}
	for name, d := range map[string]Duration{
		"clone_timeout": h.CloneTimeout, "boot_timeout": h.BootTimeout,
		"runner_start_timeout": h.RunnerStartTimeout, "idle_timeout": h.IdleTimeout,
		"teardown_timeout": h.TeardownTimeout,
	} {
		if d.Duration < time.Second {
			bad("host.%s must be at least 1s", name)
		}
	}

	if len(c.Pools) == 0 && c.Recipes == nil {
		bad("at least one [[pool]] (or a [recipes] section) is required")
	}
	if c.Recipes != nil {
		c.validateRecipes(bad)
	}
	// Standby VMs hold slots. With several pools (recipes make pools and
	// build images too), leave at least one slot that standbys never take,
	// or other jobs and builds could wait forever.
	idle := 0
	for _, p := range c.Pools {
		idle += p.MinIdle
	}
	if (len(c.Pools) > 1 || c.Recipes != nil) && idle >= h.MaxMacOSVMs {
		bad("the pools' min_idle add up to %d; with several pools or with recipes it must stay below host.max_macos_vms (%d)", idle, h.MaxMacOSVMs)
	}
	seen := map[string]bool{}
	slugs := map[string]string{}
	for i, p := range c.Pools {
		where := fmt.Sprintf("pool[%d]", i)
		if p.Name != "" {
			where = fmt.Sprintf("pool %q", p.Name)
		}
		if !poolNameRe.MatchString(p.Name) {
			bad("%s: name must be 1-63 characters of letters, digits, '.', '_' or '-'", where)
		}
		if seen[strings.ToLower(p.Name)] {
			bad("%s: duplicate pool name", where)
		}
		seen[strings.ToLower(p.Name)] = true
		if other, ok := slugs[Slug(p.Name)]; ok && p.Name != "" {
			bad("%s: VM names would clash with pool %q", where, other)
		}
		slugs[Slug(p.Name)] = p.Name
		for _, l := range p.Labels {
			if !poolNameRe.MatchString(l) {
				bad("%s: label %q is not valid", where, l)
			}
		}
		if p.Image == "" {
			bad("%s: image is required", where)
		} else if strings.HasPrefix(p.Image, h.VMNamePrefix+"-") {
			// tasuki deletes VMs with its prefix; an image must never look like one.
			bad("%s: image %q must not start with %q", where, p.Image, h.VMNamePrefix+"-")
		}
		if p.CPU < 0 || p.MemoryGB < 0 {
			bad("%s: cpu and memory_gb must not be negative", where)
		}
		if p.MaxRunners < 1 || p.MaxRunners > h.MaxMacOSVMs {
			bad("%s: max_runners must be between 1 and host.max_macos_vms (%d)", where, h.MaxMacOSVMs)
		}
		if p.MinIdle < 0 || p.MinIdle > p.MaxRunners {
			bad("%s: min_idle must be between 0 and max_runners", where)
		}
		if p.MaxJobDuration.Duration < time.Minute {
			bad("%s: max_job_duration must be at least 1m", where)
		}
		if d := p.HeadStart.Duration; d < 0 || d > MaxHeadStart {
			bad("%s: head_start must be between 0 and %s", where, MaxHeadStart)
		}
		dirs := map[string]bool{}
		for _, d := range p.Dirs {
			if !dirNameRe.MatchString(d.Name) {
				bad("%s: dir name %q may only contain letters, digits, '_' and '-'", where, d.Name)
			}
			if dirs[d.Name] {
				bad("%s: duplicate dir name %q", where, d.Name)
			}
			dirs[d.Name] = true
			if !filepath.IsAbs(d.HostPath) {
				bad("%s: dir %q: host_path must be an absolute path (or start with ~/)", where, d.Name)
			} else if strings.ContainsAny(d.HostPath, ":,") {
				bad("%s: dir %q: host_path must not contain ':' or ','", where, d.Name)
			}
		}
	}
	return errors.Join(errs...)
}

func (c *Config) validateRecipes(bad func(string, ...any)) {
	r, h := c.Recipes, c.Host
	switch {
	case r.GitURL == "" && r.LocalDir == "":
		bad("recipes: set git_url or local_dir")
	case r.GitURL != "" && r.LocalDir != "":
		bad("recipes: set only one of git_url and local_dir")
	}
	if r.GitURL != "" && strings.HasPrefix(r.GitURL, "-") {
		bad("recipes.git_url is not valid")
	}
	if r.GitBranch != "" && !branchRe.MatchString(r.GitBranch) {
		bad("recipes.git_branch %q is not a valid branch name", r.GitBranch)
	}
	if r.GitSSHKeyPath != "" && r.GitURL == "" {
		bad("recipes.git_ssh_key_path needs recipes.git_url")
	}
	if r.LocalDir != "" && !filepath.IsAbs(r.LocalDir) {
		bad("recipes.local_dir must be an absolute path (or start with ~/)")
	}
	if !filepath.IsLocal(r.Subdir) {
		bad("recipes.subdir must be a relative path inside the repository")
	}
	if r.PollInterval.Duration < 10*time.Second {
		bad("recipes.poll_interval must be at least 10s")
	}
	if r.MaxBuildTime.Duration < time.Minute {
		bad("recipes.max_build_time must be at least 1m")
	}
	if !filepath.IsAbs(r.LogDir) {
		bad("recipes.log_dir must be an absolute path (or start with ~/)")
	}
	if len(r.Bases) == 0 {
		bad("recipes.bases must name at least one base image")
	}
	for name, img := range r.Bases {
		if !poolNameRe.MatchString(name) {
			bad("recipes.bases: name %q is not valid", name)
		}
		if img == "" {
			bad("recipes.bases.%s: image is required", name)
		} else if strings.HasPrefix(img, h.VMNamePrefix+"-") {
			bad("recipes.bases.%s: image %q must not start with %q", name, img, h.VMNamePrefix+"-")
		}
	}
	static := map[string]bool{}
	for _, p := range c.Pools {
		static[p.Name] = true
	}
	for name, d := range r.HeadStart {
		if !poolNameRe.MatchString(name) {
			bad("recipes.head_start: name %q is not valid", name)
		} else if static[name] {
			bad("recipes.head_start: %q is a [[pool]]: set its own head_start", name)
		}
		if d.Duration < 0 || d.Duration > MaxHeadStart {
			bad("recipes.head_start.%s must be between 0 and %s", name, MaxHeadStart)
		}
	}
}

// Slug turns a pool name into the lowercase form used inside VM names.
func Slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}
