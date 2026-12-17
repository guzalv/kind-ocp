// Package version reports the kind-ocp build's version. One source
// serves the CLI and the kindocp library: the main module's version
// in Go's build info. The go command records it for `go build` and
// `go install` — the tag at a release tag, a commit-naming
// pseudo-version otherwise, "+dirty" appended on a dirty tree — so a
// release binary and a checkout build of the same tagged source print
// the same value, and no release-time stamping step exists or is
// needed. Builds that record no version — `go run` and `go test`
// binaries, or -buildvcs=false — print unknownVersion; they carry no
// comparable metadata, so nothing downstream may treat the two as a
// meaningful comparison.
package version

import "runtime/debug"

// unknownVersion is what a build that recorded no version prints;
// Version never returns a blank string.
const unknownVersion = "(unknown)"

// Version returns the running kind-ocp build's version: the module
// version the go command recorded at build, else unknownVersion.
func Version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return unknownVersion
}
