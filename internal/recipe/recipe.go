// Package recipe reads image recipes. A recipe is a directory with a
// recipe.toml, which names the base image and the pool's settings, and a
// setup.sh, which tasuki runs inside a VM cloned from the base to make the
// image. Any other files in the directory are copied into the VM next to
// setup.sh.
package recipe

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/bettalab-me/tasuki/internal/config"
)

// File names every recipe has.
const (
	SpecFile  = "recipe.toml"
	SetupFile = "setup.sh"
)

// Limits on what a recipe directory may hold. Recipes are scripts and small
// configuration files; large downloads belong in setup.sh.
const (
	maxFiles = 1000
	maxBytes = 32 << 20
)

// Recipe is one parsed recipe directory.
type Recipe struct {
	Name           string // directory name; also the pool and scale set name
	Base           string // a key of recipes.bases
	CPU            int    // 0: keep the base image's setting
	MemoryGB       int    // 0: keep the base image's setting
	MaxRunners     int    // 0: host.max_macos_vms
	MaxJobDuration time.Duration
	SetupTimeout   time.Duration // 0: recipes.max_build_time
	Files          []File        // sorted by path
	Hash           string        // SHA-256 of the files, hex
}

// File is one file of a recipe, read into memory so that a build uses
// exactly what was hashed, whatever happens to the directory meanwhile.
type File struct {
	Path string // slash-separated, relative to the recipe directory
	Exec bool
	Data []byte
}

type spec struct {
	Base           string          `toml:"base"`
	CPU            int             `toml:"cpu"`
	MemoryGB       int             `toml:"memory_gb"`
	MaxRunners     int             `toml:"max_runners"`
	MaxJobDuration config.Duration `toml:"max_job_duration"`
	SetupTimeout   config.Duration `toml:"setup_timeout"`
}

// Recipe names become scale set names (the value of `runs-on:`) and parts of
// VM names, so they are kept simple.
var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidName reports whether name can be a recipe name.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// Scan reads every recipe directory in dir. Hidden entries and plain files
// (such as a README) are skipped. A directory that is not a valid recipe is
// reported in bad, keyed by its name, instead of failing the whole scan.
func Scan(dir string) (recipes []*Recipe, bad map[string]error, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	bad = map[string]error{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if e.Type()&fs.ModeSymlink != 0 {
			bad[name] = errors.New("recipe directories must not be symbolic links")
			continue
		}
		if !e.IsDir() {
			continue
		}
		r, err := Load(filepath.Join(dir, name))
		if err != nil {
			bad[name] = err
			continue
		}
		recipes = append(recipes, r)
	}
	return recipes, bad, nil
}

// Load reads one recipe directory.
func Load(dir string) (*Recipe, error) {
	name := filepath.Base(dir)
	if !ValidName(name) {
		return nil, errors.New("recipe names may only contain lowercase letters, digits, '.', '_' and '-' (at most 63, starting with a letter or digit)")
	}
	files, err := readFiles(dir)
	if err != nil {
		return nil, err
	}
	var specData []byte
	hasSetup := false
	for _, f := range files {
		switch f.Path {
		case SpecFile:
			specData = f.Data
		case SetupFile:
			hasSetup = true
		}
	}
	if specData == nil {
		return nil, fmt.Errorf("%s is missing", SpecFile)
	}
	if !hasSetup {
		return nil, fmt.Errorf("%s is missing", SetupFile)
	}

	var sp spec
	md, err := toml.Decode(string(specData), &sp)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", SpecFile, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("%s: unknown keys: %s", SpecFile, strings.Join(keys, ", "))
	}
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(SpecFile+": "+format, a...)) }
	if sp.Base == "" {
		bad("base is required")
	}
	if sp.CPU < 0 || sp.MemoryGB < 0 || sp.MaxRunners < 0 {
		bad("cpu, memory_gb and max_runners must not be negative")
	}
	if d := sp.MaxJobDuration.Duration; d != 0 && d < time.Minute {
		bad("max_job_duration must be at least 1m")
	}
	if d := sp.SetupTimeout.Duration; d != 0 && d < time.Minute {
		bad("setup_timeout must be at least 1m")
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return &Recipe{
		Name:           name,
		Base:           sp.Base,
		CPU:            sp.CPU,
		MemoryGB:       sp.MemoryGB,
		MaxRunners:     sp.MaxRunners,
		MaxJobDuration: sp.MaxJobDuration.Duration,
		SetupTimeout:   sp.SetupTimeout.Duration,
		Files:          files,
		Hash:           hashFiles(files),
	}, nil
}

// readFiles reads every regular file below dir. Symbolic links and other
// special files are refused: a link could make tasuki copy any file it can
// read on the host into an image.
func readFiles(dir string) ([]File, error) {
	var files []File
	total := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s: symbolic links are not allowed in a recipe", rel)
		case !d.Type().IsRegular():
			return fmt.Errorf("%s: only regular files are allowed in a recipe", rel)
		}
		if len(files) >= maxFiles {
			return fmt.Errorf("a recipe may hold at most %d files", maxFiles)
		}
		data, mode, err := readRegular(path, maxBytes-total)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		total += len(data)
		files = append(files, File{Path: rel, Exec: mode&0o111 != 0, Data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// readRegular reads a file that must be a regular file with one link,
// checked on the opened file so that it cannot be swapped for a link in
// between. At most limit bytes are accepted.
func readRegular(path string, limit int) ([]byte, fs.FileMode, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return nil, 0, errors.New("only regular files are allowed in a recipe")
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys.Nlink > 1 {
		return nil, 0, errors.New("hard links are not allowed in a recipe")
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, 0, err
	}
	if len(data) > limit {
		return nil, 0, fmt.Errorf("a recipe may hold at most %d MB", maxBytes>>20)
	}
	return data, st.Mode(), nil
}

func hashFiles(files []File) string {
	h := sha256.New()
	for _, f := range files {
		exec := "0"
		if f.Exec {
			exec = "1"
		}
		fmt.Fprintf(h, "%s\x00%s\x00%d\x00", f.Path, exec, len(f.Data))
		h.Write(f.Data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ImageHash combines everything an image built from r depends on: the
// recipe's files, the base image (its name and a stamp that changes when it
// is rebuilt) and extra inputs such as tasuki's public key. The result is
// short enough for VM names.
func ImageHash(r *Recipe, baseImage, baseStamp string, extra ...string) string {
	h := sha256.New()
	fmt.Fprintf(h, "recipe\x00%s\x00base\x00%s\x00%s\x00", r.Hash, baseImage, baseStamp)
	for _, e := range extra {
		fmt.Fprintf(h, "%s\x00", e)
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// WriteTar writes the recipe's files as a tar stream. setup.sh is always
// executable.
func (r *Recipe) WriteTar(w io.Writer) error {
	tw := tar.NewWriter(w)
	now := time.Now().Truncate(time.Second)
	for _, f := range r.Files {
		mode := int64(0o644)
		if f.Exec || f.Path == SetupFile {
			mode = 0o755
		}
		hdr := &tar.Header{
			Name:     f.Path,
			Mode:     mode,
			Size:     int64(len(f.Data)),
			Typeflag: tar.TypeReg,
			ModTime:  now,
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return err
		}
	}
	return tw.Close()
}
