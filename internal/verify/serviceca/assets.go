package serviceca

// The committed manifests: the upstream sources the render assembles,
// the servicecas CRD, and the rendered operator asset. Embedded and
// read through the loader in serviceca.go; the render test pins every
// committed byte against the pin tables.

import (
	"embed"
	"io/fs"
)

//go:embed manifests/sources/*.yaml
var sourceFS embed.FS

//go:embed manifests/operator.yaml
var operatorAsset string

//go:embed manifests/servicecas.crd.yaml
var servicecasCRD string

// assetPath is the operator asset's path inside this package, for
// error messages.
const assetPath = "manifests/operator.yaml"

// sourceManifests reads every committed source manifest into a map
// keyed by its file name. The render test (and a future regeneration
// tool) read the sources through this one loader, so the pin table,
// the render, and the checks all see the same bytes.
func sourceManifests() (map[string][]byte, error) {
	entries, err := fs.ReadDir(sourceFS, "manifests/sources")
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		b, err := sourceFS.ReadFile("manifests/sources/" + e.Name())
		if err != nil {
			return nil, err
		}
		out[e.Name()] = b
	}
	return out, nil
}
