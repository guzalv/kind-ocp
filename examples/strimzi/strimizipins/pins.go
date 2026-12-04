// Package strimizipins holds the Strimzi example's pins, in their own
// package so tools/check-pins and tools/pin-strimzi-catalog read the
// same values the example enforces — the chartpins precedent. All
// pins are immutable digests or exact versions; the regeneration tool
// verifies every image that runs on a cluster carries linux/amd64 and
// linux/arm64 before it writes anything.
//
// Bump: resolve the new OperatorHub community-operators bundle digest
// (the strimzi-1.x channel head in the operatorhub.io catalog), edit
// the constants below, run `make pin-strimzi-catalog`, commit the
// regenerated manifests, then delete and re-create the clusters
// before running the example: the install's binding gate refuses a
// cluster whose catalog server was staged from different bytes, so a
// pin bump is delete-and-recreate by design (the running operator
// would keep serving the old bytes otherwise). The CSV version, the
// Kafka version, and the Kafka image must move together: the tool
// refuses a bundle whose CSV version disagrees with OperatorVersion,
// and the Kafka image is the one that CSV's image map carries for
// KafkaVersion.
package strimizipins

const (
	// CraneModule and CraneVersion pin the one external tool the
	// regeneration reads the registries through. `go install` with
	// GOBIN pointed at a private directory resolves exactly that
	// version and verifies its checksums against the module proxy's
	// database. The values match the CO proof's crane pin (same tool,
	// same GO-2026-6865 advisory, no reachable path in this use); the
	// example carries its own copy so the two pins can bump
	// independently, and each is covered by its own staleness entry.
	// The advisory was reassessed at v0.22.1, 2026-12-04: the release
	// still pins compress v1.19.2 (fix is v1.20.2), and this
	// example's reads stay gzip-only, so the claim holds.
	CraneModule  = "github.com/google/go-containerregistry/cmd/crane"
	CraneVersion = "v0.22.1"

	// BundleImage is the digest-pinned OperatorHub community-operators
	// bundle the committed catalog manifests are extracted from — the
	// digest the operatorhub.io catalog itself records for the
	// strimzi-kafka-operator package's strimzi-1.x channel head. The
	// bundle is a single-platform (linux/amd64) image: it is a content
	// source the regeneration tool reads, never an image a cluster
	// runs, and its /manifests content is platform-independent YAML.
	// The extraction hash-verifies the manifest bytes against this
	// digest before anything is pulled.
	BundleImage = "quay.io/operatorhubio/strimzi-kafka-operator@sha256:85796fd7dc692783ef3878f3e300576755d81da853d4bd3abb9df869a77c60ac"

	// OperatorVersion is the CSV version inside the pinned bundle.
	// The regeneration tool refuses a bundle whose CSV version
	// disagrees with it, so the pin table cannot drift from the
	// committed content.
	OperatorVersion = "1.3.2"

	// CatalogServerImage is the digest-pinned image the example's
	// catalog server runs: the operator-registry release the pinned
	// OLM release's own configmap-registry image rides (the plain opm
	// image — multi-arch where the configmap-operator-registry image
	// publishes no arm64), carrying /usr/bin/opm and
	// /usr/bin/grpc_health_probe as a non-root user.
	CatalogServerImage = "quay.io/operator-framework/opm:v1.73.0@sha256:e5a6220603fb4504d58c6e3e488386b817e3695c906a62ee0370b5faedc3799a"

	// KafkaVersion is the Kafka broker version the example runs. It
	// must be one of the versions the pinned CSV's STRIMZI_KAFKA_IMAGES
	// map carries; the map is what makes the deployed brokers
	// digest-pinned.
	KafkaVersion = "4.3.2"

	// KafkaImage is the digest the CSV's image map carries for
	// KafkaVersion — the image the example's brokers and MirrorMaker 2
	// run through the operator's env map, and the image whose CLI
	// tools the readiness gate execs in the broker pods. Recorded
	// here so the tools the proof runs and the catalog cannot drift
	// apart, and verified by the regeneration tool against the
	// committed CSV's map.
	KafkaImage = "quay.io/strimzi/kafka@sha256:bc23e15a057a5e26e19b10eaa5be4d727b2483a1fe63f9645dcbeca4116d1013"
)
