// Package control is the local control channel of a running tasuki: an
// HTTP API on a Unix socket that only the owner can open. Nothing listens
// on the network.
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/bettalab-me/tasuki/internal/pool"
	"github.com/bettalab-me/tasuki/internal/scheduler"
)

// SocketName is the socket's file name inside host.state_dir.
const SocketName = "tasuki.sock"

// Status is what `tasuki status` shows.
type Status struct {
	Version     string           `json:"version"`
	PID         int              `json:"pid"`
	StartedAt   time.Time        `json:"started_at"`
	Draining    bool             `json:"draining"`
	DiskFreeGB  int              `json:"disk_free_gb"`
	MinFreeGB   int              `json:"min_free_disk_gb"`
	Scheduler   scheduler.Status `json:"scheduler"`
	Pools       []pool.Status    `json:"pools"`
	Recipes     *RecipesStatus   `json:"recipes,omitempty"`
	RunningVMs  int              `json:"running_vms"`
	Builds      int              `json:"builds"`
	Holds       []Hold           `json:"holds"`
	GeneratedAt time.Time        `json:"generated_at"`
}

// Hold is a slot kept for a VM that tasuki does not run (`tasuki hold`).
type Hold struct {
	Name  string    `json:"name"`
	Slot  int       `json:"slot"`
	Since time.Time `json:"since"`
}

// HoldEvent is the line the hold endpoint sends once the slot is held.
type HoldEvent struct {
	Slot int `json:"slot"`
}

var holdName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// ValidHoldName reports whether name may name a hold.
func ValidHoldName(name string) bool { return holdName.MatchString(name) }

// RecipesStatus describes the recipe pools.
type RecipesStatus struct {
	Source    string         `json:"source"`
	Revision  string         `json:"revision,omitempty"`
	LastSync  *time.Time     `json:"last_sync,omitempty"`
	SyncError string         `json:"sync_error,omitempty"`
	Recipes   []RecipeStatus `json:"recipes"`
	// Invalid lists recipe directories that are not used, and why.
	Invalid map[string]string `json:"invalid,omitempty"`
}

// RecipeStatus is one recipe and its pool's image.
type RecipeStatus struct {
	Name          string     `json:"name"`
	Base          string     `json:"base"`
	Image         string     `json:"image,omitempty"` // served now
	Want          string     `json:"want,omitempty"`  // for the current recipe and base
	WantError     string     `json:"want_error,omitempty"`
	Building      bool       `json:"building"`
	BuildingSince *time.Time `json:"building_since,omitempty"`
	Removing      bool       `json:"removing"`
	Failures      int        `json:"consecutive_failures"`
	RetryAt       *time.Time `json:"retry_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	LastLog       string     `json:"last_log,omitempty"`
	LastBuilt     *time.Time `json:"last_built,omitempty"`
	// Invalid is set when the recipe's directory is broken now; the last
	// good version is still served.
	Invalid string `json:"invalid,omitempty"`
}

// Daemon is what the server needs from the running process.
type Daemon interface {
	Status() Status
	SetDraining(on bool)
	// Hold waits, ahead of jobs, for a slot for a VM tasuki does not run.
	// It fails only when ctx ends first. Call release exactly once.
	Hold(ctx context.Context, name string) (slot int, release func(), err error)
}

// Serve listens on the socket in stateDir until ctx ends.
func Serve(ctx context.Context, stateDir string, d Daemon) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(stateDir, SocketName)
	// A stale socket from a crashed process; the instance lock guarantees
	// no other tasuki is serving it.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, d.Status())
	})
	mux.HandleFunc("POST /drain", func(w http.ResponseWriter, r *http.Request) {
		d.SetDraining(true)
		writeJSON(w, d.Status())
	})
	mux.HandleFunc("POST /resume", func(w http.ResponseWriter, r *http.Request) {
		d.SetDraining(false)
		writeJSON(w, d.Status())
	})
	// A hold lasts as long as the request: the response's status line goes
	// out at once, one HoldEvent line once the slot is held, and the slot is
	// released when the client hangs up or tasuki stops.
	mux.HandleFunc("POST /hold", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if !ValidHoldName(name) {
			http.Error(w, "name: 1 to 64 letters, digits or ._:-, starting with a letter or digit", http.StatusBadRequest)
			return
		}
		rc := http.NewResponseController(w)
		hctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		if err := rc.Flush(); err != nil {
			return
		}
		slot, release, err := d.Hold(hctx, name)
		if err != nil {
			return
		}
		defer release()
		if err := json.NewEncoder(w).Encode(HoldEvent{Slot: slot}); err != nil {
			return
		}
		if err := rc.Flush(); err != nil {
			return
		}
		<-hctx.Done()
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	err = srv.Serve(ln)
	_ = os.Remove(path)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// Client talks to a running tasuki.
type Client struct {
	http   *http.Client
	stream *http.Client // no timeout, for Hold
}

// NewClient returns a client for the socket in stateDir.
func NewClient(stateDir string) *Client {
	path := filepath.Join(stateDir, SocketName)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}
	return &Client{
		http:   &http.Client{Timeout: 10 * time.Second, Transport: tr},
		stream: &http.Client{Transport: tr},
	}
}

// ErrHoldLost means the connection to tasuki ended before ctx did: tasuki
// stopped or restarted, and the slot (or the place in the queue) is gone.
var ErrHoldLost = errors.New("tasuki ended the hold (it stopped or restarted)")

// Hold asks the running tasuki for a slot named name, ahead of waiting jobs.
// It calls granted once the slot is held and keeps it until ctx ends, then
// returns nil. It returns ErrNotRunning if tasuki does not answer, and
// ErrHoldLost if tasuki goes away first.
func (c *Client) Hold(ctx context.Context, name string, granted func(slot int)) error {
	req, err := http.NewRequestWithContext(ctx, "POST", "http://tasuki/hold?name="+url.QueryEscape(name), nil)
	if err != nil {
		return err
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		var opErr *net.OpError
		if errors.As(err, &opErr) {
			return ErrNotRunning
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("POST /hold: %s: %s", resp.Status, b)
	}
	var ev HoldEvent
	if err := json.NewDecoder(resp.Body).Decode(&ev); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return ErrHoldLost
	}
	granted(ev.Slot)
	_, _ = io.Copy(io.Discard, resp.Body)
	if ctx.Err() != nil {
		return nil
	}
	return ErrHoldLost
}

// ErrNotRunning means nothing answered on the socket.
var ErrNotRunning = errors.New("tasuki is not running (no answer on its control socket)")

func (c *Client) do(ctx context.Context, method, path string) (*Status, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://tasuki"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) {
			return nil, ErrNotRunning
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, b)
	}
	var st Status
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Status fetches the status.
func (c *Client) Status(ctx context.Context) (*Status, error) { return c.do(ctx, "GET", "/status") }

// Drain stops starting new VMs.
func (c *Client) Drain(ctx context.Context) (*Status, error) { return c.do(ctx, "POST", "/drain") }

// Resume starts VMs again after Drain.
func (c *Client) Resume(ctx context.Context) (*Status, error) { return c.do(ctx, "POST", "/resume") }
