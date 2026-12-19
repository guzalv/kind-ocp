package main

import (
	"fmt"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
)

// Reads the sigs.k8s.io/kind requirement from go.mod — the enforcing
// location of the kind library pin. Parsed with golang.org/x/mod/modfile,
// the parser behind the go command's own go.mod tooling. Only require
// directives are consulted — exclude and replace lines naming the
// module cannot fabricate a pin — and the requirements must agree: an
// ambiguous pin is a structural failure. A version listed twice is not.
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
