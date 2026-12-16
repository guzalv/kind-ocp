package cli

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/stackrox/kind-ocp/kindocp"
)

func newDeleteCmd(vals *flagValues, build clientBuilder) *cobra.Command {
	var recover bool
	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete the prefix's proven clusters and clear all state.",
		Long: `Delete every kind cluster whose name has the exact generated shape
<prefix>-<positive integer> — including clusters left over from a run with a
larger count — and remove the whole per-prefix state directory (kubeconfigs
and records). Clusters belonging to other prefixes are never touched.

A cluster is deleted only when kind-ocp can prove it owns it: its state
record exists, its control-plane container is the one create recorded,
and the instance its exported kubeconfig serves matches the record.
When any matching
cluster cannot be proven, nothing is deleted and the run prints the
--recover command, which removes every matching cluster without the
ownership proof — the recovery path for interrupted creates (a half-created
cluster carries no record; a create that died before the API answered
leaves an unbound one). Idempotent: absent clusters and absent state are
not errors, and a later create starts from zero state.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(cmd, vals)
			if err != nil {
				return err
			}
			log := newLogger(cmd)
			client, err := build(cfg, log)
			if err != nil {
				return err
			}
			var opts []kindocp.DeleteOptions
			if recover {
				opts = append(opts, kindocp.DeleteOptions{Recover: true})
			}
			deleted, err := client.Delete(cmd.Context(), opts...)
			if err != nil {
				printfErr(cmd, "delete failed (re-run is safe): %v", err)
				if errors.Is(err, kindocp.ErrUnproven) {
					printfErr(cmd, "To remove the cluster(s) anyway, without the ownership proof, run:")
					printfErr(cmd, "  kind-ocp delete --recover %s", scopeFlags(cfg))
				}
				return err
			}
			if len(deleted) == 0 {
				printfOut(cmd, "no clusters to delete (prefix %q)", cfg.Prefix)
			}
			for _, name := range deleted {
				printfOut(cmd, "deleted %s", name)
			}
			printfOut(cmd, "state cleared under %s", client.StateRoot())
			return nil
		},
	}
	cmd.Flags().BoolVar(&recover, "recover", false,
		"remove every <prefix>-<n> cluster without the ownership proof (recovery for interrupted creates)")
	return cmd
}
