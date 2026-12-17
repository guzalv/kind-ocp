package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/internal/shell"
	"github.com/stackrox/kind-ocp/kindocp"
)

// resolveConfig resolves the example's flags through kind-ocp's own
// resolution path. The example never reads a config file or KIND_OCP_*
// environment: it is a recipe with its own shape (always profile
// full), and an ambient config would change what it deploys. --count
// carries the recipe's own default (2, the topology's floor), not
// kind-ocp's, so it always overlays: an explicit zero stays a zero
// the ≥2 guard refuses — never a default in disguise.
func resolveConfig(prefix, stateRoot string, count int) (*config.Config, error) {
	flags := config.Flags{Count: &count}
	if prefix != "" {
		flags.Prefix = &prefix
	}
	if stateRoot != "" {
		flags.StateRoot = &stateRoot
	}
	return config.Resolve(flags, config.Env{})
}

// ensureClusters creates or reuses the prefix's clusters through the
// kind-ocp façade and returns the records plus each cluster's
// kubeconfig path. Reuse is the façade's own reconcile.
func ensureClusters(ctx context.Context, cfg *config.Config, log *slog.Logger) ([]kindocp.Record, map[string]string, error) {
	client, err := kindocp.New(kindocp.Options{Config: cfg, Log: log})
	if err != nil {
		return nil, nil, fmt.Errorf("building the kind-ocp client: %w", err)
	}
	records, err := client.Create(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the clusters (they are kept for debugging; kind-ocp delete cleans up): %w", err)
	}
	kubeconfigs := make(map[string]string, len(records))
	for _, rec := range records {
		path, err := client.Kubeconfig(ctx, rec.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving the kubeconfig for %s: %w", rec.Name, err)
		}
		kubeconfigs[rec.Name] = path
	}
	return records, kubeconfigs, nil
}

// joinNames renders the cluster names for a summary line.
func joinNames(records []kindocp.Record) string {
	names := make([]string, 0, len(records))
	for _, rec := range records {
		names = append(names, rec.Name)
	}
	return strings.Join(names, " ")
}

// deleteCommand renders the cleanup command for the run's prefix and
// state root, shell-quoted so a copy-paste survives spaces. The empty
// --config pins it against an ambient KIND_OCP_CONFIG.
func deleteCommand(cfg *config.Config) string {
	return fmt.Sprintf("kind-ocp delete --config '' --prefix %s --state-root %s",
		shell.Quote(cfg.Prefix), shell.Quote(cfg.StateRoot))
}
