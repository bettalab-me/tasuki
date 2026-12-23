package vm

import (
	"os"
	"path/filepath"
	"testing"
)

func executable(t *testing.T, dir, script string) string {
	t.Helper()
	p := filepath.Join(dir, "tart")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindTart(t *testing.T) {
	oldMise, oldBrew := misePaths, brewPaths
	t.Cleanup(func() { misePaths, brewPaths = oldMise, oldBrew })
	misePaths, brewPaths = nil, nil

	configured := executable(t, t.TempDir(), "")
	inPath := executable(t, t.TempDir(), "")
	brew := executable(t, t.TempDir(), "")

	t.Setenv("PATH", t.TempDir())
	if p, err := FindTart(""); err == nil {
		t.Fatalf("found %s, want an error", p)
	}
	if _, err := FindTart(filepath.Join(t.TempDir(), "tart")); err == nil {
		t.Error("a configured path that does not exist must be an error")
	}

	// As a LaunchDaemon: tart is installed with Homebrew, but not in $PATH.
	brewPaths = []string{filepath.Join(t.TempDir(), "tart"), brew}
	if p, err := FindTart(""); err != nil || p != brew {
		t.Errorf("got %q, %v; want Homebrew's %q", p, err, brew)
	}
	t.Setenv("PATH", filepath.Dir(inPath))
	if p, err := FindTart(""); err != nil || p != inPath {
		t.Errorf("got %q, %v; want %q from $PATH", p, err, inPath)
	}
	if p, err := FindTart(configured); err != nil || p != configured {
		t.Errorf("got %q, %v; want the configured %q", p, err, configured)
	}
}
