package recipe

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func goodRecipe(t *testing.T, dir string) {
	t.Helper()
	write(t, filepath.Join(dir, SpecFile), "base = \"xcode-26.6\"\ncpu = 4\nmax_job_duration = \"2h\"\n", 0o644)
	write(t, filepath.Join(dir, SetupFile), "#!/bin/bash\necho hi\n", 0o644)
	write(t, filepath.Join(dir, "files", "Brewfile"), "brew \"jq\"\n", 0o644)
}

func TestScan(t *testing.T) {
	root := t.TempDir()
	goodRecipe(t, filepath.Join(root, "app-foo"))
	write(t, filepath.Join(root, "README.md"), "docs", 0o644)
	write(t, filepath.Join(root, ".hidden", SpecFile), "base = \"x\"", 0o644)
	write(t, filepath.Join(root, "no-setup", SpecFile), "base = \"x\"", 0o644)
	goodRecipe(t, filepath.Join(root, "Bad_Name"))
	write(t, filepath.Join(root, "typo", SpecFile), "base = \"x\"\ncpus = 4\n", 0o644)
	write(t, filepath.Join(root, "typo", SetupFile), "", 0o644)
	goodRecipe(t, filepath.Join(root, "linked"))
	if err := os.Symlink("/etc/hosts", filepath.Join(root, "linked", "hosts")); err != nil {
		t.Fatal(err)
	}

	recipes, bad, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(recipes) != 1 || recipes[0].Name != "app-foo" {
		t.Fatalf("recipes = %+v", recipes)
	}
	r := recipes[0]
	if r.Base != "xcode-26.6" || r.CPU != 4 || r.MaxJobDuration != 2*time.Hour || len(r.Files) != 3 {
		t.Errorf("recipe = %+v", r)
	}
	for name, want := range map[string]string{
		"no-setup": "setup.sh is missing",
		"Bad_Name": "recipe names",
		"typo":     "unknown keys: cpus",
		"linked":   "symbolic links",
	} {
		if err := bad[name]; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("bad[%s] = %v, want %q", name, err, want)
		}
	}
	if _, ok := bad[".hidden"]; ok {
		t.Error("hidden directories should be skipped")
	}
	if len(bad) != 4 {
		t.Errorf("bad = %v", bad)
	}
}

func TestHashChangesWithContentAndMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	goodRecipe(t, dir)
	load := func() *Recipe {
		t.Helper()
		r, err := Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	h1 := load().Hash
	if h2 := load().Hash; h1 != h2 {
		t.Fatal("hash is not stable")
	}
	write(t, filepath.Join(dir, "files", "Brewfile"), "brew \"yq\"\n", 0o644)
	h3 := load().Hash
	if h3 == h1 {
		t.Error("hash did not change with content")
	}
	if err := os.Chmod(filepath.Join(dir, "files", "Brewfile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if h4 := load().Hash; h4 == h3 {
		t.Error("hash did not change with the executable bit")
	}

	r := load()
	a := ImageHash(r, "xcode-26.6", "stamp1", "key")
	if len(a) != 12 || a != ImageHash(r, "xcode-26.6", "stamp1", "key") {
		t.Errorf("ImageHash = %q", a)
	}
	for _, b := range []string{
		ImageHash(r, "xcode-26.6", "stamp2", "key"),
		ImageHash(r, "xcode-26.6-2027-01", "stamp1", "key"),
		ImageHash(r, "xcode-26.6", "stamp1", "other key"),
	} {
		if b == a {
			t.Error("ImageHash ignored an input")
		}
	}
}

func TestWriteTar(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	goodRecipe(t, dir)
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := r.WriteTar(&buf); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&buf)
	got := map[string]int64{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got[hdr.Name] = hdr.Mode
	}
	want := map[string]int64{SpecFile: 0o644, SetupFile: 0o755, "files/Brewfile": 0o644}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: mode %o, want %o (all: %v)", k, got[k], v, got)
		}
	}
}

func TestLoadRejectsBadSpec(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	write(t, filepath.Join(dir, SetupFile), "", 0o644)
	for spec, want := range map[string]string{
		"cpu = 2\n":                              "base is required",
		"base = \"b\"\ncpu = -1\n":               "must not be negative",
		"base = \"b\"\nsetup_timeout = \"5s\"\n": "setup_timeout",
	} {
		write(t, filepath.Join(dir, SpecFile), spec, 0o644)
		if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("spec %q: err = %v, want %q", spec, err, want)
		}
	}
}

func TestHardLinksAreRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	goodRecipe(t, dir)
	outside := filepath.Join(t.TempDir(), "secret")
	write(t, outside, "secret", 0o600)
	if err := os.Link(outside, filepath.Join(dir, "files", "copy")); err != nil {
		t.Skipf("hard links not supported: %v", err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("err = %v", err)
	}
}

func TestExampleRecipes(t *testing.T) {
	recipes, bad, err := Scan("../../examples/recipes")
	if err != nil {
		t.Fatal(err)
	}
	if len(recipes) == 0 || len(bad) > 0 {
		t.Errorf("%d good recipes, bad: %v", len(recipes), bad)
	}
}

// TestSpecIsDocumented makes sure that docs/recipes.md lists every key of
// recipe.toml, and no others.
func TestSpecIsDocumented(t *testing.T) {
	b, err := os.ReadFile("../../docs/recipes.md")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z_]+)` \\|").FindAllStringSubmatch(string(b), -1) {
		listed[m[1]] = true
	}
	typ := reflect.TypeFor[spec]()
	for i := range typ.NumField() {
		key := typ.Field(i).Tag.Get("toml")
		if !listed[key] {
			t.Errorf("key %s is not in docs/recipes.md", key)
		}
		delete(listed, key)
	}
	for key := range listed {
		t.Errorf("docs/recipes.md lists %s, which does not exist", key)
	}
}
