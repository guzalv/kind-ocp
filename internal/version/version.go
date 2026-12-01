// Package version reports the running kind-ocp binary's version.
//
// Release binaries carry their release tag, stamped at link time;
// `go install github.com/guzalv/kind-ocp/cmd/kind-ocp@<tag>` builds
// carry the tag through the Go build info instead. Current resolves
// both, which is what `kind-ocp version` prints and what the release
// smokes assert against.
package version

import "runtime/debug"

// Version is the release tag stamped into release binaries at link
// time: -ldflags "-X github.com/guzalv/kind-ocp/internal/version.Version=v0.2.0".
// Empty means the build was not stamped; Current then falls back to
// the module version recorded in the build info.
var Version string

// Devel is reported when no stamp and no module version identify the
// build: a plain go build from a checkout. Go itself spells a
// checkout's module version the same way, so every unstamped build
// reports one consistent marker.
const Devel = "(devel)"

// readBuildInfo is debug.ReadBuildInfo; a variable so tests can pin
// the fallback's inputs.
var readBuildInfo = debug.ReadBuildInfo

// Current returns the version the running binary reports: the
// link-time stamp when set, else the module version the build info
// carries (a go install at a tag records it; a checkout build records
// Devel), else Devel.
func Current() string {
	if Version != "" {
		return Version
	}
	if info, ok := readBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return Devel
}
