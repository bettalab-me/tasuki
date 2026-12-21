// Package gitsync keeps a local checkout of one branch of a Git repository
// up to date with the git command.
package gitsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Repo is one branch of a repository and the directory it is checked out in.
// The checkout belongs to tasuki: every Sync throws away local changes.
type Repo struct {
	URL    string
	Branch string
	Dir    string
	// SSHKeyPath is an optional private key (such as a read-only deploy
	// key) for ssh:// and git@ URLs. Host keys are then trusted on first
	// use and remembered in KnownHostsPath.
	SSHKeyPath     string
	KnownHostsPath string
	// Git is the git binary; empty means "git" from $PATH.
	Git string
}

// Sync fetches the branch and checks it out, replacing whatever was in the
// work tree. It returns the commit that is checked out.
func (r *Repo) Sync(ctx context.Context) (string, error) {
	if _, err := os.Stat(filepath.Join(r.Dir, ".git")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(r.Dir, 0o700); err != nil {
			return "", err
		}
		if _, err := r.git(ctx, "init", "-q"); err != nil {
			return "", err
		}
		if _, err := r.git(ctx, "remote", "add", "origin", r.URL); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else if _, err := r.git(ctx, "remote", "set-url", "origin", r.URL); err != nil {
		// An earlier first sync may have stopped before adding the remote.
		if _, err := r.git(ctx, "remote", "add", "origin", r.URL); err != nil {
			return "", err
		}
	}
	ref := "refs/remotes/origin/" + r.Branch
	if _, err := r.git(ctx, "fetch", "-q", "--depth=1", "--no-tags", "origin", "+refs/heads/"+r.Branch+":"+ref); err != nil {
		return "", err
	}
	if _, err := r.git(ctx, "checkout", "-q", "--force", "--detach", ref); err != nil {
		return "", err
	}
	if _, err := r.git(ctx, "clean", "-q", "-ffdx"); err != nil {
		return "", err
	}
	return r.Head(ctx)
}

// Head returns the commit checked out now, or "" if there is no checkout.
func (r *Repo) Head(ctx context.Context) (string, error) {
	if _, err := os.Stat(filepath.Join(r.Dir, ".git")); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	out, err := r.git(ctx, "rev-parse", "--verify", "-q", "HEAD")
	if err != nil {
		return "", nil // a repository without a checkout yet
	}
	return out, nil
}

// RemoteHead returns the commit the branch points to in the remote
// repository, without touching the checkout. It checks that the repository
// can be reached with the configured key.
func (r *Repo) RemoteHead(ctx context.Context) (string, error) {
	out, err := r.gitIn(ctx, "/", "ls-remote", "--heads", "--", r.URL, "refs/heads/"+r.Branch)
	if err != nil {
		return "", err
	}
	commit, _, _ := strings.Cut(out, "\t")
	if commit == "" {
		return "", fmt.Errorf("branch %s not found in %s", r.Branch, r.URL)
	}
	return commit, nil
}

func (r *Repo) git(ctx context.Context, args ...string) (string, error) {
	return r.gitIn(ctx, r.Dir, args...)
}

func (r *Repo) gitIn(ctx context.Context, dir string, args ...string) (string, error) {
	bin := r.Git
	if bin == "" {
		bin = "git"
	}
	// No hooks, and no questions on a terminal: tasuki runs unattended.
	full := append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null", "-c", "advice.detachedHead=false"}, args...)
	cmd := exec.CommandContext(ctx, bin, full...)
	cmd.Dir = "/"
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/usr/bin/false", "SSH_ASKPASS=/usr/bin/false")
	if r.SSHKeyPath != "" {
		ssh := "ssh -i " + shellQuote(r.SSHKeyPath) +
			" -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=accept-new" +
			" -o ConnectTimeout=30 -o ServerAliveInterval=15 -o ServerAliveCountMax=4"
		if r.KnownHostsPath != "" {
			ssh += " -o UserKnownHostsFile=" + shellQuote(r.KnownHostsPath)
		}
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+ssh)
	}
	// When ctx ends, git is killed, but its ssh or https helper may hold
	// the output pipes open; don't wait for it.
	cmd.WaitDelay = 10 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("git %s: %w", args[0], ctx.Err())
		}
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
