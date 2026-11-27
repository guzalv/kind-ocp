package main

import (
	"fmt"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
)

// kindLibraryVersion reads the sigs.k8s.io/kind requirement from the
// module's go.mod — the enforcing location of the kind library pin
// (the node image's source policy tracks the two together). The file
// is parsed with golang.org/x/mod/modfile, the syntax-level parser
// behind the go command's own go.mod tooling (go mod edit), so
// directive syntax, quoted paths and versions, and version
// canonicalization come from the parser, not from local scanning —
// this is syntax parsing, not the go command's full module
// validation. Only require directives are consulted — f.Require
// holds requirements alone, so exclude and replace lines naming the
// module cannot fabricate a pin — and the requirements must agree:
// conflicting versions leave the pin ambiguous, and an ambiguous
// inventory is a structural failure (the go command's readonly mode
// likewise refuses the file; go mod edit alone accepts it). A
// version listed more than once is not ambiguous.
func kindLibraryVersion(gomod string) (string, error) {
	const module = "sigs.k8s.io/kind"
	f, err := modfile.Parse("go.mod", []byte(gomod), nil)
	if err != nil {
		return "", fmt.Errorf("go.mod does not parse: %v", err)
	}
	var versions []string
	for _, require := range f.Require {
		if require.Mod.Path == module && !slices.Contains(versions, require.Mod.Version) {
			versions = append(versions, require.Mod.Version)
		}
	}
	switch len(versions) {
	case 1:
		return versions[0], nil
	case 0:
		return "", fmt.Errorf("go.mod carries no sigs.k8s.io/kind requirement")
	default:
		return "", fmt.Errorf("go.mod carries conflicting sigs.k8s.io/kind requirements: %s (go mod tidy resolves the file)", strings.Join(versions, ", "))
	}
}
