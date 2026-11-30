// Package safename defines the one rule every layer-cache name and
// content pin must satisfy: the identifiers that name directories in
// kind-ocp's state tree. Shared by layers.Registry.Register (layer
// names) and state.Store.CacheDirFor (layer and pin), so the two agree
// on what two distinct identifiers are.
package safename

import (
	"fmt"
	"regexp"
)

// namePattern is the safe alphabet: lowercase ASCII letters and digits
// with '-' inside, starting and ending alphanumeric — the shape of a
// layer name or a git commit SHA.
var namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// Name checks that id is safe as a directory name inside kind-ocp's
// state tree.
//
// Lowercase-only ASCII keeps the mapping unambiguous: macOS resolves
// ACME-cache and acme-cache to the same directory, and non-ASCII
// names can collide through Unicode normalization. The response is
// rejection, never normalization: the identifier is also the
// registry's and the config file's key, so lowercasing it would trade
// one collision for another.
func Name(id string) error {
	if namePattern.MatchString(id) {
		return nil
	}
	return fmt.Errorf(
		"%q is not a safe state-tree name: it must be lowercase ASCII letters and digits, with '-' inside (the shape of %q or a commit SHA) — on a case-insensitive filesystem, two names that differ only by case are one directory, so kind-ocp refuses them instead of letting them share files",
		id, "openshift-api-crds")
}
