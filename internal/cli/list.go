package cli

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/stackrox/kind-ocp/kindocp"
)

// listOutputFlagUsage documents the output flag's consumer contract; the
// kubeconfig sentences are the settled semantics (pinned by test).
const listOutputFlagUsage = "output `format`: \"table\" or \"json\"\n\n" +
	`JSON emits one object per cluster — the table's fields plus "kubeconfig",
which is the path of the kubeconfig copy in kind-ocp's state directory,
the same path "kind-ocp kubeconfig NAME" prints when that copy exists.
It is null when no copy exists. An unmanaged cluster can hold a copy.
For example: one the kubeconfig command exported (that export creates
no record), or one left behind when a managed cluster's record was
lost. That command re-exports from the live cluster when the copy is
missing. The value does not promise an existing file, and list never
re-exports it. A copy that exists but does not verify as private and
caller-owned fails the whole command, and so does a copy whose
verified path is not valid UTF-8: JSON cannot carry such a path
without changing it.`

func newListCmd(vals *flagValues, build clientBuilder) *cobra.Command {
	jsonOut := false
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List prefix-scoped clusters with state and applied layers.",
		Args:  cobra.NoArgs,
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
			infos, err := client.List(cmd.Context())
			if err != nil {
				return err
			}
			if jsonOut {
				return renderListJSON(cmd, client, infos)
			}
			return renderListTable(cmd, infos)
		},
	}
	// FuncP rejects anything but the two formats at flag-parse time, so
	// an invalid value fails the command before any work runs.
	cmd.Flags().FuncP("output", "o", listOutputFlagUsage, func(v string) error {
		switch v {
		case "table":
			jsonOut = false
		case "json":
			jsonOut = true
		default:
			return fmt.Errorf("must be %q or %q", "table", "json")
		}
		return nil
	})
	return cmd
}

// renderListTable is the default output: the table the GitHub actions
// parse (header first, one row per cluster, name in the first column).
func renderListTable(cmd *cobra.Command, infos []kindocp.ClusterInfo) error {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 3, ' ', 0)
	render := func(f string, args ...any) {
		// Rendering errors on a broken pipe are not actionable.
		_, _ = fmt.Fprintf(w, f+"\n", args...)
	}
	render("NAME\tCONTEXT\tSTATE\tRECORD\tPROFILE\tLAYERS")
	for _, i := range infos {
		render("%s\t%s\t%s\t%s\t%s\t%s",
			i.Name, i.Context, i.State, recordColumn(i), i.Profile, joinLayers(i.Layers))
	}
	return w.Flush()
}

// listRecord is one cluster's object in list's JSON output: the table's
// row as data, plus the state copy's kubeconfig path. The field set is a
// consumer contract from the first release that ships it; the unit
// golden pins it.
type listRecord struct {
	Name       string   `json:"name"`
	Context    string   `json:"context"`
	State      string   `json:"state"`
	Record     string   `json:"record"`
	Profile    string   `json:"profile"`
	Layers     []string `json:"layers"`
	Kubeconfig *string  `json:"kubeconfig"`
}

// renderListJSON emits the table's records as a JSON array in table row
// order, with each cluster's cached kubeconfig path or null. The
// kubeconfig lookup fails closed: a copy that exists but does not verify
// fails the whole command before anything reaches stdout, and so does a
// stdout that cannot be written. A verified path that is not valid
// UTF-8 is refused the same way: the JSON encoder would replace its
// bytes and name a path kind-ocp never verified, and the path a
// consumer receives must be the path the state checks verified.
func renderListJSON(cmd *cobra.Command, client *kindocp.Client, infos []kindocp.ClusterInfo) error {
	records := make([]listRecord, 0, len(infos))
	for _, i := range infos {
		path, found, err := client.CachedKubeconfig(i.Name)
		if err != nil {
			return err
		}
		var kubeconfig *string
		if found {
			// JSON replaces invalid UTF-8 with U+FFFD, which names a
			// different path than the walk verified; such bytes are
			// legal in a path (a trusted alias can resolve into a
			// name that is not valid UTF-8), so refuse rather than
			// emit a path kind-ocp did not verify.
			if !utf8.ValidString(path) {
				return fmt.Errorf(
					"cluster %s: the kubeconfig copy's verified path is not valid UTF-8 (%q) — JSON would have to replace its bytes and name a path kind-ocp never verified; the table output and the kubeconfig command still work, or move the state tree onto a path that is valid UTF-8",
					i.Name, path)
			}
			kubeconfig = &path
		}
		layers := i.Layers
		if layers == nil {
			layers = []string{}
		}
		records = append(records, listRecord{
			Name:       i.Name,
			Context:    i.Context,
			State:      i.State,
			Record:     recordColumn(i),
			Profile:    i.Profile,
			Layers:     layers,
			Kubeconfig: kubeconfig,
		})
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(records)
}

// recordColumn is the table's RECORD column: the record status for a
// managed cluster, "unmanaged" for one kind-ocp holds no record for.
// The JSON output carries the same value, so the two cannot disagree.
func recordColumn(i kindocp.ClusterInfo) string {
	if !i.Managed {
		return "unmanaged"
	}
	return i.Status
}

func joinLayers(layers []string) string {
	out := ""
	for i, l := range layers {
		if i > 0 {
			out += ","
		}
		out += l
	}
	return out
}
