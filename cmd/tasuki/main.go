// Command tasuki runs GitHub Actions jobs in throwaway Tart macOS VMs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/bettalab-me/tasuki/internal/config"
	"github.com/bettalab-me/tasuki/internal/daemon"
	"github.com/bettalab-me/tasuki/internal/logfile"
)

// version is set at build time with -ldflags "-X main.version=..."; see
// buildVersion for builds without it.
var version = "dev"

func init() { version = buildVersion(version) }

// buildVersion returns v, or for a plain build ("dev") the version the Go
// toolchain recorded: the module version for `go install ...@v1.2.3`, or a
// pseudo-version from the Git checkout for `go build`.
func buildVersion(v string) string {
	if v != "dev" {
		return v
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return v
}

const usage = `tasuki runs GitHub Actions jobs in throwaway Tart macOS VMs.

Usage:
  tasuki run      [-config FILE]          serve jobs (in the foreground; launchd runs this)
  tasuki status   [-config FILE] [-json]  show pools, VMs and slots of the running tasuki
  tasuki drain    [-config FILE] [-wait]  stop starting new VMs; running jobs finish
  tasuki resume   [-config FILE]          start VMs again after drain
  tasuki hold     [-config FILE] [-name NAME] [-retry]
                                          keep a slot for a VM tasuki does not run,
                                          until stdin closes or Ctrl-C
  tasuki check    [-config FILE]          check configuration, GitHub, Tart, images and disk
  tasuki cleanup  [-config FILE]          delete leftover VMs (only while tasuki is stopped)
  tasuki version

The default config file is $TASUKI_CONFIG or ~/.config/tasuki/config.toml.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "run":
		err = cmdRun(args)
	case "status":
		err = cmdStatus(args)
	case "drain":
		err = cmdDrain(args)
	case "resume":
		err = cmdResume(args)
	case "hold":
		err = cmdHold(args)
	case "check":
		err = cmdCheck(args)
	case "cleanup":
		err = cmdCleanup(args)
	case "version", "-version", "--version":
		fmt.Println("tasuki", version)
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		var ec exitCode
		if errors.As(err, &ec) {
			os.Exit(int(ec))
		}
		fmt.Fprintln(os.Stderr, "tasuki:", err)
		os.Exit(1)
	}
}

// exitCode ends the program with a status but without printing anything.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func newFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	path := fs.String("config", config.DefaultPath(), "config file")
	return fs, path
}

func newLogger(h config.Host, w io.Writer) *slog.Logger {
	var level slog.Level
	_ = level.UnmarshalText([]byte(h.LogLevel))
	opts := &slog.HandlerOptions{Level: level}
	if h.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

func cmdRun(args []string) error {
	fs, path := newFlags("run")
	_ = fs.Parse(args)
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	var out io.Writer = os.Stderr
	if h := cfg.Host; h.LogFile != "" {
		f, err := logfile.Open(h.LogFile, int64(h.LogMaxSizeMB)<<20, h.LogKeep)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}
	log := newLogger(cfg.Host, out)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		s := <-sigs
		log.Info("signal received; shutting down (send it again to exit at once)", "signal", s.String())
		cancel()
		<-sigs
		log.Error("second signal: exiting without cleanup")
		os.Exit(1)
	}()

	if err := daemon.Run(ctx, cfg, version, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("tasuki stopped", "error", err)
		return exitCode(1)
	}
	return nil
}
