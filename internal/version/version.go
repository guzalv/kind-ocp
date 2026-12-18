// Package version reports the kind-ocp build's version. One source
// serves the CLI and the kindocp library: the version Go's build
// info records for the kind-ocp module — Main's for a binary built
// from this module (the CLI, the in-module examples), the
// kind-ocp dependency's for a downstream embedding. The go command
// records it for `go build` and in-module `go install` — the tag at
// a release tag, a commit-naming pseudo-version otherwise, "+dirty"
// appended on a dirty tree — so a release binary and a checkout
// build of the same tagged source print the same value, and no
// release-time stamping step exists or is needed. `go run
// -buildvcs=true` (the flag the documented example commands carry)
// records it too; plain `go run`, `go test` binaries,
// -buildvcs=false, and a local replacement of the module record
// none and print unknownVersion; a replacement by another module
// reports that module's path@version. A version that was not
// recorded carries no comparable metadata, so nothing downstream
// may treat the two as a meaningful comparison. The repository-root
// VERSION file is not a source here: it names the release the
// consumer GitHub Actions install and the docs spell, while the tag
// is the build identity — a binary built at any commit reports
// what its build recorded, and the file would only restate or
// stale-shadow it. The file feeds the actions and the docs only.
package version

import (
	"fmt"
	"runtime/debug"
)

// unknownVersion is what a build that recorded no version prints;
// Version never returns a blank string.
const unknownVersion = "(unknown)"

// modulePath selects the kind-ocp entry in the build info: Main for
// a binary built from this module, Deps for a downstream embedding.
const modulePath = "github.com/stackrox/kind-ocp"

// Version returns the kind-ocp version the running build carries:
// the module version the go command recorded at build, else
// unknownVersion. A local replacement of the module records no
// version, so a downstream built against a checkout prints
// unknownVersion rather than the nominal version its go.mod lists.
func Version() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return unknownVersion
	}
	return ofBuildInfo(bi)
}

func ofBuildInfo(bi *debug.BuildInfo) string {
	if bi.Main.Path == modulePath {
		return recorded(bi.Main.Version)
	}
	for _, dep := range bi.Deps {
		if dep.Path != modulePath {
			continue
		}
		if dep.Replace == nil {
			return recorded(dep.Version)
		}
		// A replaced dependency's Version is nominal — what go.mod
		// lists, not the code that runs. A directory replacement
		// records none; a module replacement records its own. A
		// replacement at another path is a different module that
		// may share upstream's tag, so it reports path@version and
		// never compares equal to the bare upstream version.
		rep := dep.Replace
		v := recorded(rep.Version)
		if rep.Path != modulePath && v != unknownVersion {
			v = rep.Path + "@" + v
		}
		return v
	}
	return unknownVersion
}

// recorded maps a module version onto what Version reports: builds
// that recorded none — "" or the go command's "(devel)" — get the
// placeholder.
func recorded(v string) string {
	if v == "" || v == "(devel)" {
		return unknownVersion
	}
	return v
}

// Known reports whether v is a version some build recorded: neither
// the placeholder nor the empty string (a state record that predates
// the creatorVersion field).
func Known(v string) bool {
	return v != "" && v != unknownVersion
}

// Skew reports whether creator and verifier carry recorded versions
// that differ — the state verify names with an advisory row. Builds
// that recorded no version keep today's behavior: no skew.
func Skew(creator, verifier string) bool {
	return Known(creator) && Known(verifier) && creator != verifier
}

// DriftHint names creator/verifier version skew as a possible cause
// of an image-ref drift: the image-building layers derive their
// expected refs from the running binary's embedded source, so a
// cluster created by one build and verified by another can carry
// refs this build never produced. Each version its build recorded is
// named; a build that recorded none says so. The hint begins with
// "; " so it appends to the drift finding's own sentence.
func DriftHint(creator, verifier string) string {
	return fmt.Sprintf("; creator/verifier version skew is a possible cause: the cluster was created by %s and verified by %s",
		named(creator), named(verifier))
}

func named(v string) string {
	if Known(v) {
		return "kind-ocp " + v
	}
	return "a kind-ocp build that recorded no version"
}
