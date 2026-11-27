package main

import (
	"fmt"

	"golang.org/x/mod/modfile"
)

// kindLibraryVersion reads the sigs.k8s.io/kind requirement from the
// module's go.mod — the enforcing location of the kind library pin
// (the node image's source policy tracks the two together). The file
// is parsed with golang.org/x/mod/modfile, the module-file parser
// behind the go command's own go.mod tooling, so whatever the go
// command accepts is accepted here and whatever it refuses is a
// structural failure: quoted paths and versions, canonicalization,
// and directive syntax all come from the parser, not from local
// scanning. Only require directives are consulted — f.Require holds
// requirements alone, so exclude and replace lines naming the module
// cannot fabricate a pin.
func kindLibraryVersion(gomod string) (string, error) {
	const module = "sigs.k8s.io/kind"
	f, err := modfile.Parse("go.mod", []byte(gomod), nil)
	if err != nil {
		return "", fmt.Errorf("go.mod does not parse: %v", err)
	}
	for _, require := range f.Require {
		if require.Mod.Path == module {
			return require.Mod.Version, nil
		}
	}
	return "", fmt.Errorf("go.mod carries no sigs.k8s.io/kind requirement")
}
