package cli

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/guzalv/kind-ocp/kindocp"
)

// listOutputFlagUsage documents the output flag's consumer contract; the
// kubeconfig sentences are the settled semantics (pinned by test).
const listOutputFlagUsage = `output format: "table" or "json"

JSON emits one object per cluster — the table's fields plus "kubeconfig",
which is the path of the kubeconfig copy in kind-ocp's state directory,
the same path "kind-ocp kubeconfig NAME" prints when that copy exists.
It is null when no copy exists (an unmanaged cluster has none; the
kubeconfig command re-exports from the live cluster in that case). The
value does not promise an existing file, and list never re-exports it.`

// outputFormat is the list command's -o flag value. Set rejects anything
// but the two formats at flag-parse time, so an invalid value fails the
// command before any work runs.
type outputFormat string

func (f *outputFormat) String() string { return string(*f) }

func (f *outputFormat) Set(v string) error {
	switch v {
	case "table", "json":
		*f = outputFormat(v)
		return nil
	}
	return fmt.Errorf("must be %q or %q", "table", "json")
}

func (f *outputFormat) Type() string { return "string" }

func newListCmd(vals *flagValues, build clientBuilder) *cobra.Command {
	format := outputFormat("table")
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
			if format == "json" {
				return renderListJSON(cmd, client, infos)
			}
			return renderListTable(cmd, infos)
		},
	}
	cmd.Flags().VarP(&format, "output", "o", listOutputFlagUsage)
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
// fails the whole command before anything reaches stdout.
func renderListJSON(cmd *cobra.Command, client *kindocp.Client, infos []kindocp.ClusterInfo) error {
	records := make([]listRecord, 0, len(infos))
	for _, i := range infos {
		path, found, err := client.CachedKubeconfig(i.Name)
		if err != nil {
			return err
		}
		var kubeconfig *string
		if found {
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
	b, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	printfOut(cmd, "%s", b)
	return nil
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
