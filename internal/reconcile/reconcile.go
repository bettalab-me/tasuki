// Package reconcile removes what an earlier tasuki process left behind:
// runner VMs and their runner registrations on GitHub.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/actions/scaleset"

	"github.com/bettalab-me/tasuki/internal/names"
	"github.com/bettalab-me/tasuki/internal/vm"
)

// Driver is the part of the Tart driver cleanup needs.
type Driver interface {
	List(ctx context.Context) ([]vm.Info, error)
	Stop(ctx context.Context, name string, timeout time.Duration) error
	Delete(ctx context.Context, name string) error
}

// RunnerLookup finds runner registrations by name.
type RunnerLookup interface {
	GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error)
}

// Leftovers lists local VMs whose names have the exact shape of tasuki's
// VM names. Images and other VMs never match.
func Leftovers(ctx context.Context, d Driver, prefix string) ([]vm.Info, error) {
	all, err := d.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []vm.Info
	for _, v := range all {
		if v.Source == "local" && names.IsManaged(prefix, v.Name) {
			out = append(out, v)
		}
	}
	return out, nil
}

// Cleanup stops and deletes leftover VMs, then has the janitor remove the
// runners registered under their names. lookup and j may be nil to skip
// GitHub. It returns the names of the VMs it removed.
func Cleanup(ctx context.Context, d Driver, lookup RunnerLookup, j *Janitor, prefix string, log *slog.Logger) ([]string, error) {
	vms, err := Leftovers(ctx, d, prefix)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, v := range vms {
		log := log.With("vm", v.Name)
		if v.Running {
			if err := d.Stop(ctx, v.Name, 2*time.Second); err != nil {
				log.Warn("could not stop leftover VM", "error", err)
			}
		}
		if err := d.Delete(ctx, v.Name); err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", v.Name, err))
			continue
		}
		log.Info("deleted leftover VM")
		removed = append(removed, v.Name)
		if lookup == nil || j == nil {
			continue
		}
		ref, err := lookup.GetRunnerByName(ctx, v.Name)
		if err != nil {
			log.Warn("could not look up runner registration", "error", err)
			continue
		}
		if ref != nil {
			j.Remove(ctx, int64(ref.ID), v.Name)
		}
	}
	return removed, errors.Join(errs...)
}
