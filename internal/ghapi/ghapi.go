// Package ghapi creates the scale set client and keeps scale sets in line
// with the configuration.
package ghapi

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"

	"github.com/actions/scaleset"

	"github.com/bettalab-me/tasuki/internal/config"
)

// NewClient authenticates as the configured GitHub App.
func NewClient(g config.GitHub, version string, log *slog.Logger) (*scaleset.Client, error) {
	if err := CheckKeyFile(g.AppPrivateKeyPath); err != nil {
		return nil, err
	}
	key, err := os.ReadFile(g.AppPrivateKeyPath)
	if err != nil {
		return nil, err
	}
	return scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
		GitHubConfigURL: g.URL,
		GitHubAppAuth: scaleset.GitHubAppAuth{
			ClientID:       g.AppClientID,
			InstallationID: g.AppInstallationID,
			PrivateKey:     string(key),
		},
		SystemInfo: scaleset.SystemInfo{System: "tasuki", Version: version},
	}, scaleset.WithLogger(log.WithGroup("scaleset")))
}

// CheckKeyFile makes sure a secret file exists and only its owner can read it.
func CheckKeyFile(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s must be readable only by its owner (chmod 600)", path)
	}
	return nil
}

// RunnerGroupID resolves the configured runner group.
func RunnerGroupID(ctx context.Context, c *scaleset.Client, name string) (int, error) {
	g, err := c.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("runner group %q: %w", name, err)
	}
	return g.ID, nil
}

// Labels returns the labels a pool's scale set should have: its name, then
// any extra labels.
func Labels(p config.Pool) []scaleset.Label {
	ls := []scaleset.Label{{Name: p.Name}}
	for _, l := range p.Labels {
		if l != p.Name {
			ls = append(ls, scaleset.Label{Name: l})
		}
	}
	return ls
}

// EnsureScaleSet gets the pool's scale set, creating it or updating its
// labels and settings when they differ. The scale sets of pools from the
// config file are never deleted by tasuki: jobs queued for them would have
// nowhere to go. (The recipe manager deletes those of removed recipes.)
func EnsureScaleSet(ctx context.Context, c *scaleset.Client, groupID int, p config.Pool, log *slog.Logger) (*scaleset.RunnerScaleSet, error) {
	want := Labels(p)
	set, err := c.GetRunnerScaleSet(ctx, groupID, p.Name)
	if err != nil {
		return nil, fmt.Errorf("get scale set %q: %w", p.Name, err)
	}
	if set == nil {
		set, err = c.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name:          p.Name,
			RunnerGroupID: groupID,
			Labels:        want,
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return nil, fmt.Errorf("create scale set %q: %w", p.Name, err)
		}
		log.Info("scale set created", "pool", p.Name, "scale_set_id", set.ID)
		return set, nil
	}
	if sameLabels(set.Labels, want) && set.RunnerSetting.DisableUpdate {
		return set, nil
	}
	upd := *set
	upd.Labels = want
	upd.RunnerSetting.DisableUpdate = true
	set, err = c.UpdateRunnerScaleSet(ctx, upd.ID, &upd)
	if err != nil {
		return nil, fmt.Errorf("update scale set %q: %w", p.Name, err)
	}
	log.Info("scale set updated", "pool", p.Name, "scale_set_id", set.ID)
	return set, nil
}

func sameLabels(a, b []scaleset.Label) bool {
	names := func(ls []scaleset.Label) []string {
		s := make([]string, len(ls))
		for i, l := range ls {
			s[i] = l.Name
		}
		sort.Strings(s)
		return s
	}
	return slices.Equal(names(a), names(b))
}
