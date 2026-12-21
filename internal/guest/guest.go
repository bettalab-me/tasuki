// Package guest talks to a VM over SSH: it waits for the VM to answer,
// renames it, and starts the GitHub Actions runner inside it.
package guest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Dialer opens SSH connections to VMs with tasuki's private key.
type Dialer struct {
	user   string
	signer ssh.Signer
}

// NewDialer reads the private key (it must not have a passphrase).
func NewDialer(keyPath, user string) (*Dialer, error) {
	st, err := os.Stat(keyPath)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be readable only by its owner (chmod 600)", keyPath)
	}
	b, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyPath, err)
	}
	return &Dialer{user: user, signer: signer}, nil
}

// PublicKey is the public half of the key the dialer logs in with.
func (d *Dialer) PublicKey() ssh.PublicKey { return d.signer.PublicKey() }

// Conn is an SSH connection to one VM.
type Conn struct {
	client *ssh.Client
	stop   chan struct{}
	once   sync.Once
}

// Dial connects once and runs `true` to make sure logins work. The VM's host
// key is accepted on first use: every VM is a fresh clone on a host-only
// network, and the key is only trusted for this one connection.
func (d *Dialer) Dial(ctx context.Context, ip string, timeout time.Duration) (*Conn, error) {
	cfg := &ssh.ClientConfig{
		User:            d.user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(d.signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec // see doc comment
		Timeout:         timeout,
	}
	nd := net.Dialer{Timeout: timeout}
	addr := net.JoinHostPort(ip, "22")
	tcp, err := nd.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	_ = tcp.SetDeadline(time.Now().Add(timeout))
	c, chans, reqs, err := ssh.NewClientConn(tcp, addr, cfg)
	if err != nil {
		tcp.Close()
		return nil, err
	}
	_ = tcp.SetDeadline(time.Time{})
	conn := &Conn{client: ssh.NewClient(c, chans, reqs), stop: make(chan struct{})}
	if _, err := conn.Output(ctx, "true"); err != nil {
		conn.Close()
		return nil, err
	}
	go conn.keepalive()
	return conn, nil
}

// keepalive closes the connection when the VM stops answering, so a runner
// session on a dead VM ends instead of hanging.
func (c *Conn) keepalive() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	misses := 0
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
		res := make(chan error, 1)
		go func() {
			_, _, err := c.client.SendRequest("keepalive@openssh.com", true, nil)
			res <- err
		}()
		select {
		case err := <-res:
			if err != nil {
				misses++
			} else {
				misses = 0
			}
		case <-time.After(15 * time.Second):
			misses++
		case <-c.stop:
			return
		}
		if misses >= 3 {
			c.Close()
			return
		}
	}
}

// Close closes the connection.
func (c *Conn) Close() {
	c.once.Do(func() {
		close(c.stop)
		c.client.Close()
	})
}

// Output runs a command and returns its combined output.
func (c *Conn) Output(ctx context.Context, cmd string) (string, error) {
	var out bytes.Buffer
	err := c.run(ctx, cmd, nil, &out, &out)
	return strings.TrimSpace(out.String()), err
}

// Run runs a command with stdin (may be nil), sending its stdout and stderr
// to out. A non-zero exit status is an *ssh.ExitError.
func (c *Conn) Run(ctx context.Context, cmd string, stdin io.Reader, out io.Writer) error {
	return c.run(ctx, cmd, stdin, out, out)
}

func (c *Conn) run(ctx context.Context, cmd string, stdin io.Reader, stdout, stderr io.Writer) error {
	s, err := c.client.NewSession()
	if err != nil {
		return err
	}
	defer s.Close()
	s.Stdin, s.Stdout, s.Stderr = stdin, stdout, stderr
	if err := s.Start(cmd); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- s.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = s.Signal(ssh.SIGTERM)
		s.Close()
		return ctx.Err()
	}
}

// SetHostname renames the VM so logs and `hostname` in jobs show the VM
// name. It needs passwordless sudo for the SSH user, which Cirrus Labs'
// images have.
func (c *Conn) SetHostname(ctx context.Context, name string) error {
	local := strings.ReplaceAll(name, ".", "-")
	cmd := fmt.Sprintf("sudo -n scutil --set ComputerName %[1]s && sudo -n scutil --set LocalHostName %[1]s && sudo -n scutil --set HostName %[1]s",
		shellQuote(local))
	out, err := c.Output(ctx, cmd)
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

// RunnerEvents receives what the runner prints.
type RunnerEvents struct {
	// Line gets every output line.
	Line func(line string)
	// Listening is called once the runner is connected and waiting for a job.
	Listening func()
	// JobRunning is called when the runner picks up a job.
	JobRunning func(job string)
}

// RunRunner starts the ephemeral runner from runnerDir in a login shell and
// blocks until it exits. The JIT config goes over the session's stdin, so it
// never appears in a command line, on disk, or in logs. A nil error means
// the runner exited with status 0.
func (c *Conn) RunRunner(ctx context.Context, runnerDir, jitConfig string, ev RunnerEvents) error {
	// The outer shell reads the config into the environment; the inner login
	// shell gives the runner the same PATH as an interactive login.
	cmd := `IFS= read -r J; export ACTIONS_RUNNER_INPUT_JITCONFIG="$J"; unset J; ` +
		`exec /bin/zsh -lc ` + shellQuote("cd "+runnerDir+" && exec ./run.sh") + ` </dev/null`

	pr, pw := io.Pipe()
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		listening := false
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			if ev.Line != nil {
				ev.Line(line)
			}
			if !listening && strings.Contains(line, "Listening for Jobs") {
				listening = true
				if ev.Listening != nil {
					ev.Listening()
				}
			}
			if i := strings.Index(line, "Running job: "); i >= 0 && ev.JobRunning != nil {
				ev.JobRunning(line[i+len("Running job: "):])
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	err := c.run(ctx, cmd, strings.NewReader(jitConfig+"\n"), pw, pw)
	pw.Close()
	<-scanned
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		return fmt.Errorf("runner exited with status %d", exit.ExitStatus())
	}
	return err
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
