package mco

// The committed manifests: the upstream sources the render assembles,
// the CRDs the proof applies itself, and the rendered operator asset.
// Embedded and read through the loaders here; the render test pins
// every committed byte against the pin tables.

import (
	"embed"
	"io/fs"
	"strings"
)

//go:embed manifests/sources/*.yaml
var sourceFS embed.FS

//go:embed manifests/crds/*.yaml
var crdFS embed.FS

//go:embed manifests/operator.yaml
var operatorAsset string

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

// SourceManifestsForRender exposes the committed sources to the
// regeneration path outside the package (the temporary render
// generator and, later, a regeneration tool): the same loader the
// tests read, so every consumer sees the same bytes.
func SourceManifestsForRender() (map[string][]byte, error) {
	return sourceManifests()
}

// crdManifests reads every committed CRD manifest into a map keyed by
// the CRD's metadata.name (the file name repeats it with a .crd.yaml
// suffix). The digest test pins the bytes against CRDDigests through
// this one loader.
func crdManifests() (map[string][]byte, error) {
	entries, err := fs.ReadDir(crdFS, "manifests/crds")
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		b, err := crdFS.ReadFile("manifests/crds/" + e.Name())
		if err != nil {
			return nil, err
		}
		out[strings.TrimSuffix(e.Name(), ".crd.yaml")] = b
	}
	return out, nil
}
