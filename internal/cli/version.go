package cli

import (
	"github.com/spf13/cobra"

	"github.com/stackrox/kind-ocp/internal/version"
)

// newVersionCmd prints the running build's version. It resolves no
// configuration and touches no state or Docker: a broken config file
// or a missing daemon cannot fail it.
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the kind-ocp build's version.",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			printfOut(cmd, "%s", version.Version())
		},
	}
}
