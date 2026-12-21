package gitsync

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func run(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestSync(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	upstream := filepath.Join(tmp, "upstream")
	if err := os.MkdirAll(upstream, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, upstream, "init", "-q", "-b", "main")
	commit := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(upstream, file), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		run(t, upstream, "add", "-A")
		run(t, upstream, "commit", "-q", "-m", "update "+file)
	}
	commit("a.txt", "one")

	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	r := &Repo{URL: "file://" + upstream, Branch: "main", Dir: filepath.Join(tmp, "checkout")}
	ctx := context.Background()
	if head, err := r.Head(ctx); err != nil || head != "" {
		t.Fatalf("Head before sync = %q, %v", head, err)
	}
	c1, err := r.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(r.Dir, "a.txt")); string(b) != "one" {
		t.Fatalf("a.txt = %q", b)
	}

	// Local changes are thrown away; upstream changes arrive.
	if err := os.WriteFile(filepath.Join(r.Dir, "a.txt"), []byte("local edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Dir, "stray.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	commit("b.txt", "two")
	c2, err := r.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c2 == c1 {
		t.Error("commit did not change")
	}
	if b, _ := os.ReadFile(filepath.Join(r.Dir, "a.txt")); string(b) != "one" {
		t.Errorf("a.txt = %q, local edit kept", b)
	}
	if b, _ := os.ReadFile(filepath.Join(r.Dir, "b.txt")); string(b) != "two" {
		t.Errorf("b.txt = %q", b)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, "stray.txt")); !os.IsNotExist(err) {
		t.Error("untracked file kept")
	}
	if head, _ := r.Head(ctx); head != c2 {
		t.Errorf("Head = %q, want %q", head, c2)
	}
	if rh, err := r.RemoteHead(ctx); err != nil || rh != c2 {
		t.Errorf("RemoteHead = %q, %v; want %q", rh, err, c2)
	}

	r.Branch = "missing"
	if _, err := r.Sync(ctx); err == nil {
		t.Error("sync of a missing branch succeeded")
	}
	if _, err := r.RemoteHead(ctx); err == nil {
		t.Error("RemoteHead of a missing branch succeeded")
	}
}
