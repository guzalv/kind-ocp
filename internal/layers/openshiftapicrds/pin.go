package openshiftapicrds

// The openshift/api pin. go.mod is the single source of truth for
// which openshift/api content this layer fetches; pin_gen.go (generated
// by tools/pin-openshift-api) embeds the version, the full commit SHA
// it resolves to, and the expected SHA-256 of every manifest. Bump and
// regenerate with:
//
//	go get github.com/openshift/api@<version>
//	go generate ./internal/layers/openshiftapicrds
//
// The blank import below is what keeps the openshift/api requirement
// in go.mod: nothing in this package compiles against the module's Go
// types, and `go mod tidy` drops requirements nothing imports.
// Importing one group package anchors the requirement while the linker
// drops the types from the binary: the import pins a version, it does
// not add code.

//go:generate go run github.com/stackrox/kind-ocp/tools/pin-openshift-api

import _ "github.com/openshift/api/config/v1"
