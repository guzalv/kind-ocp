package cli

import (
	"runtime"

	"github.com/spf13/cobra"

	"github.com/guzalv/kind-ocp/internal/version"
)

// newVersionCmd prints the binary's version and platform. It resolves
// no config and builds no client: it must answer wherever the binary
// runs — no Docker, no config file — which is what makes it the
// release artifacts' smoke probe (the platform identity a cross-built
// artifact reports).
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the kind-ocp version and platform.",
		Long: `Print the version and the platform (GOOS/GOARCH) of this kind-ocp
binary. Release binaries carry their release tag; go install builds
report the module version; a plain go build reports (devel).`,
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			printfOut(cmd, "kind-ocp %s %s/%s", version.Current(), runtime.GOOS, runtime.GOARCH)
		},
	}
}
